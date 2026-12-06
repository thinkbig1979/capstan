package database

import (
	"bytes"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// dumpDB is every schema object and every row of every table, as sorted
// strings, with schema_migrations.applied_at left out: it is the clock at
// migration time, not schema.
func dumpDB(t *testing.T, db *DB) []string {
	t.Helper()
	var out []string
	rows, err := db.db.Query("SELECT type, name, tbl_name, COALESCE(sql, '') FROM sqlite_master")
	require.NoError(t, err)
	var tables []string
	for rows.Next() {
		var typ, name, tbl, sqlText string
		require.NoError(t, rows.Scan(&typ, &name, &tbl, &sqlText))
		out = append(out, fmt.Sprintf("schema %s %s %s %s", typ, name, tbl, sqlText))
		if typ == "table" {
			tables = append(tables, name)
		}
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.NotEmpty(t, tables)
	// Header and connection values sqlite_master does not show. journal_mode
	// is left out: it is wal on disk and memory for :memory:, by design.
	for _, p := range []string{"user_version", "application_id", "auto_vacuum", "page_size", "encoding", "schema_version", "foreign_keys", "busy_timeout"} {
		var v string
		require.NoError(t, db.db.QueryRow("PRAGMA "+p).Scan(&v))
		out = append(out, fmt.Sprintf("pragma %s %s", p, v))
	}
	for _, tbl := range tables {
		cols := "*"
		if tbl == "schema_migrations" {
			cols = "version"
		}
		r, err := db.db.Query("SELECT " + cols + " FROM " + tbl) //nolint:gosec // G202: table names come from sqlite_master
		require.NoError(t, err)
		names, err := r.Columns()
		require.NoError(t, err)
		for r.Next() {
			vals := make([]any, len(names))
			ptrs := make([]any, len(names))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			require.NoError(t, r.Scan(ptrs...))
			out = append(out, fmt.Sprintf("row %s %v", tbl, vals))
		}
		require.NoError(t, r.Err())
		require.NoError(t, r.Close())
	}
	sort.Strings(out)
	return out
}

// A ":memory:" database, and under go test a fresh on-disk one, is a copy
// of a migrated template (agent-os-v3e2). Both must be the database the real
// path builds: an on-disk database migrated in place (newWithMigrations with
// fileTemplate false, the production path) is the reference, under both
// encryptors. This is also the one test that runs the FULL migration chain
// in place on a fresh file on every "go test ./internal/database".
func TestMemTemplate_CloneEqualsInPlaceMigration(t *testing.T) {
	for name, enc := range map[string]TokenEncryptor{
		"noEncryptor": noEncryptor{},
		"aes-gcm":     newTestEncryptor(t, "memtemplate-v3e2-secret"),
	} {
		t.Run(name, func(t *testing.T) {
			inPlace, err := newWithMigrations(t.TempDir(), enc, false)
			require.NoError(t, err)
			defer inPlace.Close()
			mem, err := NewWithMigrationsAndEncryptor(":memory:", enc)
			require.NoError(t, err)
			defer mem.Close()
			file, err := NewWithMigrationsAndEncryptor(t.TempDir(), enc)
			require.NoError(t, err)
			defer file.Close()

			want := dumpDB(t, inPlace)
			require.Contains(t, strings.Join(want, "\n"), "schema table settings ", "control: the dump reads the schema")
			require.Equal(t, want, dumpDB(t, mem), ":memory: clone")
			require.Equal(t, want, dumpDB(t, file), "on-disk clone")
		})
	}
}

// The clone must come from the template, and the template must be complete:
// RunMigrations on a clone finds every migration applied. Without this a
// missing or partial template would still pass the test above, because
// RunMigrations completes whatever the template lacks.
func TestMemTemplate_CloneAppliesNoMigration(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	db, err := NewWithMigrations(":memory:")
	require.NoError(t, err)
	defer db.Close()

	latest := migrations[len(migrations)-1].Version
	want := fmt.Sprintf("database_version=%d binary_version=%d", latest, latest)
	require.Contains(t, buf.String(), "database schema version", "control: RunMigrations logged")
	require.Contains(t, buf.String(), want, "the clone was not a complete template copy")
}

// Clones never share pages: a write to one is invisible in another, and in a
// clone made after it.
func TestMemTemplate_ClonesAreIndependent(t *testing.T) {
	a, err := NewWithMigrations(":memory:")
	require.NoError(t, err)
	defer a.Close()
	b, err := NewWithMigrations(":memory:")
	require.NoError(t, err)
	defer b.Close()

	require.NoError(t, a.SetSetting("memtemplate_v3e2", "only-in-a"))
	v, err := a.GetSetting("memtemplate_v3e2")
	require.NoError(t, err)
	require.Equal(t, "only-in-a", v, "control: the write landed in a")

	_, err = b.GetSetting("memtemplate_v3e2")
	require.Error(t, err, "b sees a's write")
	c, err := NewWithMigrations(":memory:")
	require.NoError(t, err)
	defer c.Close()
	_, err = c.GetSetting("memtemplate_v3e2")
	require.Error(t, err, "a later clone sees a's write")
}
