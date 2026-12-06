package database

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/thinkbig1979/capstan/backend/internal/execx"
)

// openLogged opens dataDir through open and returns the migration log line.
func openLogged(t *testing.T, open func() (*DB, error)) (*DB, string) {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)
	db, err := open()
	require.NoError(t, err)
	require.Contains(t, buf.String(), "database schema version", "control: RunMigrations logged")
	return db, buf.String()
}

func latestVersionLog() string {
	latest := migrations[len(migrations)-1].Version
	return fmt.Sprintf("database_version=%d binary_version=%d", latest, latest)
}

// Under go test a fresh on-disk fixture is a template copy: RunMigrations
// finds every migration applied.
func TestFileTemplate_UsedInGoTest(t *testing.T) {
	require.True(t, useFileTemplate(), "this binary was built by go test")
	db, log := openLogged(t, func() (*DB, error) { return NewWithMigrations(t.TempDir()) })
	defer db.Close()
	require.Contains(t, log, latestVersionLog(), "a fresh fixture file was migrated in place, not copied")
}

// Production's first boot runs in a binary built by go build, where
// testing.Testing() is false: it must migrate in place. A child built by
// "go run" opens a fresh directory through the real constructor
// (testdata/firstboot) and must log database_version=0.
func TestFileTemplate_NotUsedOutsideGoTest(t *testing.T) {
	goBin, err := exec.LookPath("go")
	require.NoError(t, err, "the go tool must be on PATH for this check")
	args := []string{"run"}
	if raceBuild {
		args = append(args, "-race")
	}
	args = append(args, "./testdata/firstboot/main.go", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	cmd := execx.Command(ctx, goBin, args...)
	// Offline: everything the child needs is already in the module cache.
	cmd.Env = append(os.Environ(), "GOPROXY=off", "GOFLAGS=-mod=readonly")
	start := time.Now()
	out, err := cmd.CombinedOutput()
	t.Logf("go run firstboot took %s", time.Since(start).Round(time.Millisecond))
	require.NoError(t, err, "%s", out)
	// Exactly one migration, from version 0. A template would log twice: once
	// building it (from 0) and once opening the copy (already at the latest).
	require.Equal(t, 1, strings.Count(string(out), "database schema version"), "the child must run exactly one migration pass:\n%s", out)
	require.Contains(t, string(out), "database_version=0 ", "first boot outside go test did not migrate in place")
	require.NotContains(t, string(out), latestVersionLog(), "first boot outside go test opened a template copy")
}

// An existing database file is reopened as it is: no template over it.
func TestFileTemplate_ExistingFileIsKept(t *testing.T) {
	dir := t.TempDir()
	first, err := NewWithMigrations(dir)
	require.NoError(t, err)
	require.NoError(t, first.SetSetting("filetemplate_v3e2", "kept"))
	require.NoError(t, first.Close())

	again, err := NewWithMigrations(dir)
	require.NoError(t, err)
	defer again.Close()
	v, err := again.GetSetting("filetemplate_v3e2")
	require.NoError(t, err, "the reopened file lost its data")
	require.Equal(t, "kept", v)
}

// Two fixtures never share a file or pages.
func TestFileTemplate_ClonesAreIndependent(t *testing.T) {
	a, err := NewWithMigrations(t.TempDir())
	require.NoError(t, err)
	defer a.Close()
	b, err := NewWithMigrations(t.TempDir())
	require.NoError(t, err)
	defer b.Close()
	require.NoError(t, a.SetSetting("filetemplate_v3e2", "only-in-a"))
	v, err := a.GetSetting("filetemplate_v3e2")
	require.NoError(t, err)
	require.Equal(t, "only-in-a", v, "control: the write landed in a")
	_, err = b.GetSetting("filetemplate_v3e2")
	require.Error(t, err, "b sees a's write")
}

// What the disk path adds over :memory: is the same for a copy as for an
// in-place migration: the file's mode, WAL journaling with its side files,
// and the path the database reports.
func TestFileTemplate_FileMatchesInPlace(t *testing.T) {
	type facts struct {
		mode    os.FileMode
		journal string
		file    string
		wal     bool
	}
	read := func(db *DB, dir string) facts {
		require.NoError(t, db.SetSetting("filetemplate_v3e2", "w"))
		var f facts
		st, err := os.Stat(filepath.Join(dir, "capstan.db"))
		require.NoError(t, err)
		f.mode = st.Mode().Perm()
		require.NoError(t, db.db.QueryRow("PRAGMA journal_mode").Scan(&f.journal))
		var seq int
		var name string
		require.NoError(t, db.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &f.file))
		f.file = strings.TrimPrefix(f.file, dir)
		_, err = os.Stat(filepath.Join(dir, "capstan.db-wal"))
		f.wal = err == nil
		return f
	}
	inDir, cpDir := t.TempDir(), t.TempDir()
	inPlace, err := newWithMigrations(inDir, nil, false)
	require.NoError(t, err)
	defer inPlace.Close()
	copied, err := NewWithMigrations(cpDir)
	require.NoError(t, err)
	defer copied.Close()

	want, got := read(inPlace, inDir), read(copied, cpDir)
	require.Equal(t, "wal", want.journal, "control: the in-place file is in WAL mode")
	require.True(t, want.wal, "control: the in-place file has a -wal file after a write")
	require.Equal(t, want, got)
}

// The template is built without an encryptor and must hold no ciphertext,
// so no fixture can inherit a value sealed under another key.
func TestFileTemplate_TemplateHoldsNoCiphertext(t *testing.T) {
	db, err := NewWithMigrations(":memory:")
	require.NoError(t, err)
	defer db.Close()
	dump := strings.Join(dumpDB(t, db), "\n")
	require.Contains(t, dump, "row settings [", "control: the dump reads rows")
	require.NotContains(t, dump, SealedV2Prefix)
}

// ":memory:" is never a directory to seed: without the guard a fixture would
// write ./:memory:/capstan.db next to the test (rv-dm-v3e2c3 L2).
func TestFileTemplate_MemoryIsNotADirectory(t *testing.T) {
	_, err := os.Stat(":memory:")
	require.ErrorIs(t, err, os.ErrNotExist, "precondition: no ./:memory: before the test; a stale one (gitignored) is left by an older run, remove it")
	t.Cleanup(func() { _ = os.RemoveAll(":memory:") })

	db, err := NewWithMigrations(":memory:")
	require.NoError(t, err)
	defer db.Close()
	_, err = os.Stat(":memory:")
	require.ErrorIs(t, err, os.ErrNotExist, "a :memory: fixture created a ./:memory: directory")
}
