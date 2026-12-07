package database

import (
	"database/sql"
	"errors"
	"testing"
)

// rerunMigration27 replays migration 27 against rows seeded as a pre-27
// install would have them (agent-os-27xld). It removes any switch row and the
// version stamp first, so each case starts from the state the migration sees
// on a real upgrade.
func rerunMigration27(t *testing.T, seed map[string]string) *DB {
	t.Helper()
	db, err := NewWithMigrations(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	for _, k := range []string{"backup_schedule_enabled", "backup_schedule_interval", "backup_schedule_mode", "backup_schedule_time", "backup_schedule_days"} {
		if _, err := db.db.Exec("DELETE FROM settings WHERE key = ?", k); err != nil {
			t.Fatalf("clear %s: %v", k, err)
		}
	}
	for k, v := range seed {
		if _, err := db.db.Exec("INSERT INTO settings (key, value) VALUES (?, ?)", k, v); err != nil {
			t.Fatalf("seed %s: %v", k, err)
		}
	}
	if _, err := db.db.Exec("DELETE FROM schema_migrations WHERE version = 27"); err != nil {
		t.Fatalf("unstamp: %v", err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatalf("re-migrate: %v", err)
	}
	return db
}

// settingRow reads one row directly, reporting absence as ok=false.
func settingRow(t *testing.T, db *DB, key string) (string, bool) {
	t.Helper()
	var v string
	err := db.db.QueryRow("SELECT value FROM settings WHERE key = ?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	return v, true
}

func requireRow(t *testing.T, db *DB, key, want string) {
	t.Helper()
	got, ok := settingRow(t, db, key)
	if !ok {
		t.Fatalf("%s: no row, want %q", key, want)
	}
	if got != want {
		t.Fatalf("%s = %q, want %q", key, got, want)
	}
}

func requireNoRow(t *testing.T, db *DB, key string) {
	t.Helper()
	if got, ok := settingRow(t, db, key); ok {
		t.Fatalf("%s must not be written, got %q", key, got)
	}
}

// R2: a stored interval above 0 meant backups ran, so they stay on, at 02:00
// every day. Stored time and days from an earlier scheduled-mode try are
// replaced, per Edwin's decision 3.
func TestMigration27_IntervalAboveZeroTurnsOnAtTwoEveryDay(t *testing.T) {
	for name, seed := range map[string]map[string]string{
		"no mode row":       {"backup_schedule_interval": "60"},
		"interval mode row": {"backup_schedule_interval": "60", "backup_schedule_mode": "interval", "backup_schedule_time": "05:30", "backup_schedule_days": "1,3"},
	} {
		t.Run(name, func(t *testing.T) {
			db := rerunMigration27(t, seed)
			requireRow(t, db, "backup_schedule_enabled", "true")
			requireRow(t, db, "backup_schedule_time", "02:00")
			requireRow(t, db, "backup_schedule_days", "0,1,2,3,4,5,6")
		})
	}
}

// R3: a stored interval of 0 under a stored interval mode meant off.
func TestMigration27_IntervalZeroUnderStoredIntervalModeTurnsOff(t *testing.T) {
	db := rerunMigration27(t, map[string]string{"backup_schedule_interval": "0", "backup_schedule_mode": "interval"})
	requireRow(t, db, "backup_schedule_enabled", "false")
	requireNoRow(t, db, "backup_schedule_time")
	requireNoRow(t, db, "backup_schedule_days")
}

// R1: scheduled mode stays on, at the time and days it had.
func TestMigration27_ScheduledModeStaysOnUnchanged(t *testing.T) {
	db := rerunMigration27(t, map[string]string{
		"backup_schedule_mode": "scheduled", "backup_schedule_time": "05:30", "backup_schedule_days": "1,3",
		"backup_schedule_interval": "0",
	})
	requireRow(t, db, "backup_schedule_enabled", "true")
	requireRow(t, db, "backup_schedule_time", "05:30")
	requireRow(t, db, "backup_schedule_days", "1,3")
}

// R4: where the stored rows alone cannot say what the old code did, nothing is
// written and services.resolveScheduleEnabled reads the old keys instead. An
// interval of 0 with no stored mode is the case that matters: BACKUP_SCHEDULE_MODE
// could still have chosen scheduled mode.
func TestMigration27_UndecidableRowsWriteNothing(t *testing.T) {
	for name, seed := range map[string]map[string]string{
		"no rows":                      {},
		"interval 0, no mode row":      {"backup_schedule_interval": "0"},
		"interval mode, no interval":   {"backup_schedule_mode": "interval"},
		"interval not an integer":      {"backup_schedule_interval": "abc", "backup_schedule_mode": "interval"},
		"interval beyond Atoi's range": {"backup_schedule_interval": "99999999999999999999"},
	} {
		t.Run(name, func(t *testing.T) {
			db := rerunMigration27(t, seed)
			requireNoRow(t, db, "backup_schedule_enabled")
			requireNoRow(t, db, "backup_schedule_time")
			requireNoRow(t, db, "backup_schedule_days")
		})
	}
}

// A switch row that already exists is never overwritten, and neither are the
// time and days next to it.
func TestMigration27_ExistingSwitchIsKept(t *testing.T) {
	db := rerunMigration27(t, map[string]string{
		"backup_schedule_enabled": "false", "backup_schedule_interval": "60",
		"backup_schedule_time": "05:30", "backup_schedule_days": "1",
	})
	requireRow(t, db, "backup_schedule_enabled", "false")
	requireRow(t, db, "backup_schedule_time", "05:30")
	requireRow(t, db, "backup_schedule_days", "1")
}

// The old rows stay: the enabled fallback reads them, and a downgraded binary
// still finds them.
func TestMigration27_KeepsTheOldRows(t *testing.T) {
	db := rerunMigration27(t, map[string]string{"backup_schedule_interval": "60", "backup_schedule_mode": "interval"})
	requireRow(t, db, "backup_schedule_interval", "60")
	requireRow(t, db, "backup_schedule_mode", "interval")
}
