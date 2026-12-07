package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thinkbig1979/capstan/backend/internal/errdefs"
	_ "modernc.org/sqlite"
)

// TokenEncryptor mirrors services.Encryptor (see its doc for the formats). aad
// binds a ciphertext to the column and row it is stored in; settingAAD and
// directoryTokenAAD build it, and every caller in this package goes through
// them.
type TokenEncryptor interface {
	Encrypt(plaintext, aad string) (string, error)
	Decrypt(encoded, aad string) (string, error)
}

// SealedV2Prefix marks a v2 ciphertext: sealed with associated data that binds
// it to its column and row (agent-os-n4ca.7). It is defined here, not in
// services, because it is a property of what is stored in this database: the
// settings reader needs it to tell a v2 value from a plaintext one for the
// keys that predate encryption (plaintextTolerantSettingKeys), and this
// package cannot import services. '$' is outside the base64 alphabet, so no
// v1 or legacy ciphertext can begin with it, and rclone does not allow it in a
// remote name. Changing it makes every stored v2 value unreadable.
const SealedV2Prefix = "$capstan$v2$"

// IsSealedV2 reports whether a stored value is a v2 ciphertext.
func IsSealedV2(stored string) bool {
	return strings.HasPrefix(stored, SealedV2Prefix)
}

// ErrEncryptionUnavailable is returned by noEncryptor when the DB was built
// without an encryption key. Check with errors.Is.
//
// This aliases errdefs.ErrEncryptionUnavailable (agent-os-2fb) rather than
// declaring its own errors.New: internal/services imports internal/database
// (scanner, backup_*, actionlog, scheduler), so the reverse import would be a
// cycle, and this package used to declare its own distinct sentinel with
// identical text to work around that. Two distinct values meant
// errors.Is(this, services.ErrEncryptionUnavailable) was false, so a DB built
// directly via database.New/NewWithMigrations (bypassing
// services.NewTokenEncryptorOrDefault) surfaced its encryption failures as a
// generic 500 in handlers/respond.go instead of the actionable 422. errdefs is
// a leaf package with no internal imports, so both sides can alias the same
// identity without either importing the other.
var ErrEncryptionUnavailable = errdefs.ErrEncryptionUnavailable

// noEncryptor is the fail-closed null object installed when a DB is built with
// no encryptor (agent-os-dgj).
//
// The alternative — leaving the field literal-nil — is what made this a bug.
// Every reader/writer of a sensitive column guards on `d.encryptor != nil`, and
// a nil encryptor made that guard mean "skip encryption": SetSetting read it as
// "fail closed" (settings.go) while UpdateDirectoryCredentials read it as
// "store the token in cleartext" (directories.go). Those two readings cannot
// both be right, and the plaintext one loses. Refusing loudly here makes the
// guards agree, and makes the dangerous state unconstructible rather than
// merely unused.
//
// Note this is NOT the same as passing plaintext through: a null object that
// silently returned its input would reintroduce the exact defect behind a
// tidier name.
type noEncryptor struct{}

func (noEncryptor) Encrypt(string, string) (string, error) { return "", ErrEncryptionUnavailable }
func (noEncryptor) Decrypt(string, string) (string, error) { return "", ErrEncryptionUnavailable }

type DB struct {
	db        *sql.DB
	encryptor TokenEncryptor
}

func New(dataDir string) (*DB, error) {
	return NewWithEncryptor(dataDir, noEncryptor{})
}

// NewWithEncryptor is the single funnel every constructor in this file passes
// through, which is why the nil normalisation lives here as well as at the
// callers above: it closes the explicit-nil argument path too, so no caller
// inside or outside this package can produce a DB with a literal-nil encryptor.
//
// It cannot catch a typed nil (a nil *T stored in the interface), which is a
// non-nil interface value; see the agent-os-16m note in services/crypto.go for
// that separate hazard and why NewTokenEncryptorOrDefault returns a null object
// rather than a nil pointer.
func NewWithEncryptor(dataDir string, encryptor TokenEncryptor) (*DB, error) {
	if encryptor == nil {
		encryptor = noEncryptor{}
	}

	var dbPath string
	if dataDir == ":memory:" {
		dbPath = ":memory:"
	} else {
		if err := os.MkdirAll(dataDir, 0755); err != nil {
			return nil, err
		}
		dbPath = dbFilePath(dataDir)
	}

	// foreign_keys and busy_timeout are connection-scoped SQLite pragmas: a
	// PRAGMA run via db.Exec only applies to whichever single connection
	// happens to service that call, not to every connection the pool later
	// opens. Putting them in the DSN's _pragma query parameter makes the
	// driver (modernc.org/sqlite) re-apply them on every new connection it
	// opens, so enforcement holds across the whole pool rather than just the
	// first connection. This works the same way for the ":memory:" DSN (the
	// driver strips the "?..." suffix before opening and applies the pragmas
	// afterward), so no separate "file::memory:" form is needed here.
	dsn := dbPath + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}

	if dataDir == ":memory:" {
		// In-memory SQLite has a per-connection database: each new connection gets
		// an independent empty DB. Force a single connection so that all callers
		// (including goroutines in background) share the same database.
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	} else {
		db.SetMaxOpenConns(25)
		db.SetMaxIdleConns(5)
		db.SetConnMaxLifetime(5 * time.Minute)
		db.SetConnMaxIdleTime(1 * time.Minute)
	}

	// journal_mode is database-scoped, not connection-scoped (it's persisted
	// in the database file/shared-memory region), so a single Exec on any one
	// pooled connection is sufficient here.
	_, err = db.Exec("PRAGMA journal_mode=WAL")
	if err != nil {
		return nil, err
	}

	return &DB{db: db, encryptor: encryptor}, nil
}

// NewWithMigrations is NewWithMigrationsAndEncryptor with the fail-closed
// noEncryptor. Only tests call it; production (cmd/server/main.go) passes a
// real encryptor to NewWithMigrationsAndEncryptor.
func NewWithMigrations(dataDir string) (*DB, error) {
	return NewWithMigrationsAndEncryptor(dataDir, noEncryptor{})
}

func NewWithMigrationsAndEncryptor(dataDir string, encryptor TokenEncryptor) (*DB, error) {
	return newWithMigrations(dataDir, encryptor, useFileTemplate())
}

// useFileTemplate is true only in a binary built by "go test": a fresh
// on-disk test fixture then starts as a copy of the migrated template instead
// of migrating in place, which cost about 0.5s per fixture under -race
// (agent-os-v3e2). A binary built by "go build", production included, always
// migrates in place; TestFileTemplate_NotUsedOutsideGoTest runs one to prove it.
func useFileTemplate() bool {
	return testing.Testing()
}

// newWithMigrations is NewWithMigrationsAndEncryptor with the on-disk
// template decided by the caller, so tests can still build the in-place
// reference the template is checked against.
func newWithMigrations(dataDir string, encryptor TokenEncryptor, fileTemplate bool) (*DB, error) {
	if fileTemplate && dataDir != ":memory:" {
		if err := seedFileFromTemplate(dataDir); err != nil {
			return nil, err
		}
	}
	db, err := NewWithEncryptor(dataDir, encryptor)
	if err != nil {
		return nil, err
	}
	if dataDir == ":memory:" {
		if err := loadMemTemplate(db); err != nil {
			db.Close()
			return nil, err
		}
	}
	if err := RunMigrations(db); err != nil {
		db.Close()
		return nil, err
	}

	// Run before anything else touches backup_runs: a row this process never
	// started can only be left over from a crash or a restore of a mid-run
	// snapshot (agent-os-pid), and either way it must not be shown as running.
	//
	// A failure here is logged, not fatal: it leaves history cosmetically wrong
	// (a stale 'running' row) rather than breaking anything functional, so it
	// must not block the whole server from starting the way a real migration
	// failure does.
	if n, err := db.SweepInterruptedBackupRuns(); err != nil {
		slog.Warn("Failed to sweep interrupted backup runs", "error", err)
	} else if n > 0 {
		slog.Warn("Marked interrupted backup runs as failed on startup", "count", n)
	}

	// Same reasoning for update_history: a 'pending' row at boot is an update a
	// restart cut off, and without a completed_at retention can never delete it
	// (agent-os-2zv2). Not fatal, for the same reason as the sweep above.
	if n, err := db.SweepInterruptedUpdateHistory(); err != nil {
		slog.Warn("Failed to sweep interrupted update history", "error", err)
	} else if n > 0 {
		slog.Warn("Marked interrupted updates as failed on startup", "count", n)
	}

	// Every boot, not once: a value can arrive in an old format after the
	// upgrade too (a repository stored in clear while no key was configured,
	// a restored pre-upgrade snapshot). Not fatal, for the same reason as the
	// sweep above: a value this pass could not convert is still read through
	// its old format's arm, so nothing becomes unreadable by it failing.
	if n, err := db.ReencryptSecrets(); err != nil {
		slog.Warn("Failed to re-encrypt stored secrets to the bound format; they stay readable in their previous format", "error", err)
	} else if n > 0 {
		slog.Info("Re-encrypted stored secrets to the bound format", "count", n)
	}

	return db, nil
}

func (d *DB) Close() error {
	return d.db.Close()
}

// VacuumInto writes a consistent point-in-time copy of the database to dest
// using SQLite's `VACUUM INTO`.
//
// This is not a convenience wrapper around a file copy — it is the only correct
// way to snapshot this database. capstan.db runs in WAL mode (see the
// journal_mode pragma above), so the .db file on disk is not self-contained:
// recent commits live in the -wal sidecar until a checkpoint. Copying the file
// while writes are in flight yields a torn or stale database. VACUUM INTO runs
// through the SQL layer, so it observes a single consistent snapshot and emits
// a standalone, already-compacted database with no sidecar files.
//
// It does not block writers.
//
// dest must not already exist — SQLite refuses to overwrite, and that refusal
// is deliberate rather than something to work around: silently clobbering a
// previous snapshot would destroy the artifact a restore depends on. Callers
// remove a stale file explicitly if they intend to replace it.
func (d *DB) VacuumInto(dest string) error {
	// Parameter binding is not permitted for VACUUM INTO in SQLite, so the path
	// is interpolated. Callers construct dest from configuration, never from
	// user input; the quote-doubling keeps a path containing a single quote from
	// terminating the literal.
	quoted := "'" + strings.ReplaceAll(dest, "'", "''") + "'"
	//nolint:gosec // dest traces to BackupService.DatabaseSnapshotPath(), built from cfg.DataDir plus two hardcoded constants — never request input. quote-doubling above is the correct SQLite literal-escaping for the single-quote case, since VACUUM INTO's target does not accept parameter binding.
	if _, err := d.db.Exec("VACUUM INTO " + quoted); err != nil {
		return fmt.Errorf("vacuum into %s: %w", dest, err)
	}
	return nil
}

// notFound converts the driver's absence signal into the backend-wide
// errdefs.ErrNotFound identity, leaving every other error exactly as it was.
//
// This is the single place sql.ErrNoRows is discriminated (agent-os-ymyc).
// Before it, each of the 13 single-row getters returned sql.ErrNoRows raw and
// ~50 call sites re-derived "absent, not faulted" by hand; the ones that got it
// backwards reported a database that could not answer as a resource that does
// not exist. kind names the entity for the HTTP boundary's code and message;
// key is kept for logs and is never written into a response body.
//
// A non-absence error is returned UNWRAPPED and unchanged, so callers that
// inspect it (a decrypt failure, a closed database) see what they saw before.
func notFound(err error, kind, key string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return &errdefs.NotFoundError{Kind: kind, Key: key}
	}
	return err
}

// memTemplate is one migrated ":memory:" database, serialized once per
// process. Only tests open ":memory:" (production passes its data directory),
// and under -race a full migration costs about 0.4s against 18ms for loading
// this copy, which put the services and handlers test packages past CI's
// race budget (agent-os-v3e2). A clone still runs RunMigrations, which then
// finds nothing to apply, and every step after it, so a stale or partial
// template is completed rather than trusted. Fresh on-disk databases get a
// copy too, but only under "go test" (useFileTemplate, seedFileFromTemplate).
//
// Only the bytes are kept: a *DB built here may sit inside a synctest bubble
// (the first caller decides), and its goroutines and channels must not
// outlive the call.
var memTemplate struct {
	once sync.Once
	buf  []byte
	err  error
}

func migratedMemTemplate() ([]byte, error) {
	memTemplate.once.Do(func() {
		db, err := NewWithEncryptor(":memory:", noEncryptor{})
		if err != nil {
			memTemplate.err = fmt.Errorf("open the :memory: template: %w", err)
			return
		}
		defer db.Close()
		if err := RunMigrations(db); err != nil {
			memTemplate.err = fmt.Errorf("migrate the :memory: template: %w", err)
			return
		}
		memTemplate.buf, memTemplate.err = serializeMain(db)
	})
	return memTemplate.buf, memTemplate.err
}

// loadMemTemplate replaces db's (empty, single-connection) main database with
// a copy of the template. modernc's Deserialize copies the bytes, so clones
// never share pages.
func loadMemTemplate(db *DB) error {
	buf, err := migratedMemTemplate()
	if err != nil {
		return err
	}
	conn, err := db.db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(dc any) error {
		d, ok := dc.(interface{ Deserialize([]byte) error })
		if !ok {
			return fmt.Errorf("sqlite driver connection %T cannot deserialize", dc)
		}
		return d.Deserialize(buf)
	})
}

func serializeMain(db *DB) ([]byte, error) {
	conn, err := db.db.Conn(context.Background())
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var buf []byte
	err = conn.Raw(func(dc any) error {
		s, ok := dc.(interface{ Serialize() ([]byte, error) })
		if !ok {
			return fmt.Errorf("sqlite driver connection %T cannot serialize", dc)
		}
		var serr error
		buf, serr = s.Serialize()
		return serr
	})
	if err == nil && len(buf) == 0 {
		err = errors.New("serialized :memory: template is empty")
	}
	return buf, err
}

// seedFileFromTemplate writes the migrated template to dataDir/capstan.db
// when no database file is there yet; an existing file is left alone, so a
// reopened fixture keeps its data and migrates in place. The template's
// serialized bytes are already an SQLite file image, so they are written as
// they are: VACUUM INTO would bump the schema cookie and the backup API
// rewrites it, and either would make the copy differ from an in-place
// migration.
func seedFileFromTemplate(dataDir string) error {
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return err
	}
	buf, err := migratedMemTemplate()
	if err != nil {
		return err
	}
	dbPath := dbFilePath(dataDir)
	// O_EXCL: an existing file, whoever made it and whenever, is kept as it
	// is. 0644 is the mode SQLite gives a file it creates. Not under a stack
	// directory, and only a go test binary reaches here (useFileTemplate).
	f, err := os.OpenFile(dbPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:forbidigo,gosec // a fresh test fixture file, see above
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("create the file template at %s: %w", dbPath, err)
	}
	if _, err := f.Write(buf); err != nil {
		_ = f.Close()
		_ = os.Remove(dbPath)
		return fmt.Errorf("write the file template to %s: %w", dbPath, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(dbPath)
		return fmt.Errorf("close the file template at %s: %w", dbPath, err)
	}
	return nil
}

// dbFilePath is where a data directory keeps its database.
func dbFilePath(dataDir string) string {
	return dataDir + "/capstan.db"
}
