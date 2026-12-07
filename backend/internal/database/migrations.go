package database

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
)

// allowSchemaDowngradeEnv is the documented escape hatch for the forward-
// version guard in RunMigrations (agent-os-99j). Rollback is the operator's
// documented recovery move for a bad release (see README's Rollback
// section), so refusing outright with no way through would turn a
// rollback-safety feature into a dead end. Set to "1" only once the operator
// has confirmed the specific rollback is safe for the migrations involved --
// the guard cannot know that, it only knows the version numbers don't match.
const allowSchemaDowngradeEnv = "CAPSTAN_ALLOW_SCHEMA_DOWNGRADE"

type Migration struct {
	Version int
	Name    string
	SQL     string
	// PreCheck runs inside the same transaction as SQL, immediately before it,
	// and only when this migration has not yet been applied. It exists for
	// migrations that must validate pre-existing data before altering schema
	// and report a specific, actionable error rather than let a raw
	// constraint failure abort the migration (agent-os-tmo: a NOCASE unique
	// index built directly against pre-existing case-colliding usernames
	// fails with a bare "UNIQUE constraint failed", naming no rows).
	// SQLite's RAISE() can only be used inside a trigger body, not a plain
	// statement, so this kind of check cannot be expressed as SQL text here.
	// A non-nil error rolls back the transaction, leaving schema and
	// schema_migrations untouched, and propagates out of RunMigrations exactly
	// like any other migration failure. Nil for every migration that needs no
	// pre-check.
	PreCheck func(tx *sql.Tx) error
}

// Table rebuilds in SQLite: safe ordering (agent-os-xzq)
//
// SQLite has no ALTER COLUMN, ALTER CONSTRAINT, or DROP CONSTRAINT: widening
// a CHECK constraint, changing a column's type, or altering a foreign key
// definition all require rebuilding the table under a new CREATE TABLE and
// copying the data across. The obvious-looking approach --
//
//	ALTER TABLE parent RENAME TO parent_old;
//	CREATE TABLE parent (...);          -- new definition, original name
//	INSERT INTO parent SELECT ... FROM parent_old;
//	DROP TABLE parent_old;
//
// -- is what migration 9 (action_log_denormalized, below) uses, and it is
// safe THERE ONLY because nothing holds a foreign key referencing
// action_log. It is NOT safe for any table that has an incoming FK, and it
// fails silently at migration time, not loudly:
//
//   - ALTER TABLE parent RENAME TO parent_old makes SQLite automatically
//     rewrite the stored FK text of every CHILD table to follow the rename.
//     A child's `FOREIGN KEY (x) REFERENCES parent(id)` silently becomes
//     `FOREIGN KEY (x) REFERENCES "parent_old"(id)`.
//   - Creating a fresh `parent` (the new definition, under the original
//     name) and dropping `parent_old` then succeeds with NO ERROR, but the
//     child's FK now points at a table name that no longer exists.
//   - The first symptom is the next INSERT into the child table failing
//     with "no such table: main.parent_old" -- in production, on the first
//     write after the upgrade, naming a table nobody recognises.
//
// The safe ordering never renames OUT of the name a child FK refers to --
// it only ever renames INTO it:
//
//	CREATE TABLE parent_new (...);
//	INSERT INTO parent_new (explicit column list) SELECT ... FROM parent;
//	DROP TABLE parent;
//	ALTER TABLE parent_new RENAME TO parent;
//
// The child's FK text keeps pointing at "parent" throughout and resolves
// correctly the moment the rename lands.
//
// A second, easy-to-miss hazard applies even with the safe ordering: DROP
// TABLE parent while a child table still exists and still holds rows
// referencing it CASCADE-DELETES those rows during the drop -- but only
// when the DROP runs inside an explicit transaction with foreign_keys
// enforcement on, which is exactly how RunMigrations executes every
// migration (one multi-statement Exec inside a tx). An ad hoc probe run
// statement-by-statement and auto-committing does NOT reproduce this and
// will report a false "safe" verdict (agent-os-pid: this is exactly what
// happened on the first diagnostic attempt at migration 12, before the real
// runner was used). If the child table itself must also change shape,
// detach its data into a plain, FK-free table BEFORE the parent is touched
// at all, then drop the child (dropping a CHILD table is never a cascade
// hazard) before dropping the parent, rebuild+rename the parent, then
// rebuild the child from the detached copy.
//
// Migration 12 (backup_runs_interrupted_status, below) is the worked
// example of both hazards and their fix -- read its comment for the
// concrete SQL. TestMigration_BackupRunsInterruptedStatus_PreservesDataAndFK
// in migrations_test.go pins the result through the real migration runner,
// not a hand-assembled probe; assertRebuildForeignKeyIntact in that file is
// a reusable assertion any future rebuild migration's regression test
// should call.
//
// Decision on migration 9: left as-is. action_log has no incoming foreign
// key, so the rename-old/create-new-under-the-old-name/drop-old ordering it
// uses is correct as shipped. Rewriting a migration that has already run in
// the field is a strictly worse risk than a comment, so the fix here is
// documentation, not a schema change -- see the note at migration 9 itself,
// below.
var migrations = []Migration{
	{
		Version: 1,
		Name:    "initial_schema",
		SQL: `
CREATE TABLE IF NOT EXISTS users (
	id TEXT PRIMARY KEY,
	username TEXT UNIQUE NOT NULL,
	password TEXT NOT NULL,
	created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL,
	expires_at TIMESTAMP NOT NULL,
	created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS directories (
	path TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	is_git_repo BOOLEAN NOT NULL DEFAULT 0,
	git_remote TEXT,
	git_branch TEXT,
	scanned_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS stacks (
	id TEXT PRIMARY KEY,
	directory TEXT NOT NULL,
	compose_file TEXT NOT NULL,
	env_file TEXT,
	project_name TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'unknown',
	is_git_repo BOOLEAN NOT NULL DEFAULT 0,
	git_branch TEXT,
	git_commit TEXT,
	git_dirty BOOLEAN NOT NULL DEFAULT 0,
	git_ahead INTEGER NOT NULL DEFAULT 0,
	git_behind INTEGER NOT NULL DEFAULT 0,
	FOREIGN KEY (directory) REFERENCES directories(path) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS action_log (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL,
	stack_id TEXT,
	action TEXT NOT NULL,
	detail TEXT,
	created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
	FOREIGN KEY (stack_id) REFERENCES stacks(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_sessions_user_id ON sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_sessions_expires_at ON sessions(expires_at);
CREATE INDEX IF NOT EXISTS idx_stacks_directory ON stacks(directory);
CREATE INDEX IF NOT EXISTS idx_action_log_user_id ON action_log(user_id);
CREATE INDEX IF NOT EXISTS idx_action_log_stack_id ON action_log(stack_id);
CREATE INDEX IF NOT EXISTS idx_action_log_created_at ON action_log(created_at);
`,
	},
	{
		Version: 2,
		Name:    "default_log_retention",
		SQL: `
INSERT OR IGNORE INTO settings (key, value) VALUES ('max_log_retention_days', '90');
`,
	},
	{
		Version: 3,
		Name:    "update_scheduling_schema",
		SQL: `
CREATE TABLE IF NOT EXISTS cached_updates (
    id TEXT PRIMARY KEY,
    container_id TEXT NOT NULL,
    container_name TEXT NOT NULL,
    image TEXT NOT NULL,
    image_ref TEXT NOT NULL,
    state TEXT NOT NULL,
    stack_id TEXT,
    project_name TEXT,
    service_name TEXT,
    is_compose BOOLEAN NOT NULL DEFAULT FALSE,
    local_digest TEXT NOT NULL,
    remote_digest TEXT NOT NULL,
    scanned_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_cached_updates_container_id ON cached_updates(container_id);
CREATE INDEX IF NOT EXISTS idx_cached_updates_stack_id ON cached_updates(stack_id);

CREATE TABLE IF NOT EXISTS auto_update_policies (
    id TEXT PRIMARY KEY,
    target_type TEXT NOT NULL CHECK (target_type IN ('container', 'stack')),
    target_id TEXT NOT NULL,
    enabled BOOLEAN NOT NULL DEFAULT FALSE,
    consecutive_failures INTEGER NOT NULL DEFAULT 0,
    paused BOOLEAN NOT NULL DEFAULT FALSE,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(target_type, target_id)
);

CREATE INDEX IF NOT EXISTS idx_auto_update_policies_target ON auto_update_policies(target_type, target_id);

CREATE TABLE IF NOT EXISTS update_history (
    id TEXT PRIMARY KEY,
    container_id TEXT NOT NULL,
    container_name TEXT NOT NULL,
    stack_id TEXT,
    stack_name TEXT,
    image TEXT NOT NULL,
    old_digest TEXT,
    new_digest TEXT,
    old_image_ref TEXT,
    new_image_ref TEXT,
    status TEXT NOT NULL CHECK (status IN ('pending', 'success', 'failed', 'paused')),
    trigger TEXT NOT NULL CHECK (trigger IN ('manual', 'auto')),
    started_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    completed_at DATETIME,
    duration_ms INTEGER,
    error_message TEXT
);

CREATE INDEX IF NOT EXISTS idx_update_history_container_id ON update_history(container_id);
CREATE INDEX IF NOT EXISTS idx_update_history_stack_id ON update_history(stack_id);
CREATE INDEX IF NOT EXISTS idx_update_history_status ON update_history(status);
CREATE INDEX IF NOT EXISTS idx_update_history_trigger ON update_history(trigger);
CREATE INDEX IF NOT EXISTS idx_update_history_started_at ON update_history(started_at);

INSERT OR IGNORE INTO settings (key, value) VALUES ('update_scan_interval', '0');
INSERT OR IGNORE INTO settings (key, value) VALUES ('auto_update_enabled', 'false');
`,
	},
	{
		Version: 4,
		Name:    "directory_git_credentials",
		SQL: `
ALTER TABLE directories ADD COLUMN git_auth_type TEXT NOT NULL DEFAULT '';
ALTER TABLE directories ADD COLUMN git_ssh_key_path TEXT NOT NULL DEFAULT '';
ALTER TABLE directories ADD COLUMN git_https_user TEXT NOT NULL DEFAULT '';
ALTER TABLE directories ADD COLUMN git_https_token TEXT NOT NULL DEFAULT '';
`,
	},
	{
		Version: 5,
		Name:    "stacks_directories_setting",
		SQL: `
INSERT OR IGNORE INTO settings (key, value) VALUES ('default_stacks_dir', '');
ALTER TABLE directories ADD COLUMN root_dir TEXT NOT NULL DEFAULT '';
`,
	},
	{
		Version: 6,
		Name:    "stack_id_root_prefix_marker",
		SQL: `
INSERT OR IGNORE INTO settings (key, value) VALUES ('stack_id_version', '1');
`,
	},
	{
		Version: 7,
		Name:    "scan_depth_setting",
		SQL: `
INSERT OR IGNORE INTO settings (key, value) VALUES ('scan_depth', '1');
`,
	},
	{
		Version: 8,
		Name:    "backup_engine_schema",
		SQL: `
CREATE TABLE IF NOT EXISTS backup_policies (
    id            TEXT PRIMARY KEY,
    target_type   TEXT NOT NULL CHECK (target_type IN ('stack')),
    target_id     TEXT NOT NULL,
    enabled       BOOLEAN NOT NULL DEFAULT FALSE,
    stop_policy   TEXT NOT NULL DEFAULT 'stop'   CHECK (stop_policy IN ('stop','hot')),
    created_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(target_type, target_id)
);

CREATE TABLE IF NOT EXISTS backup_runs (
    id            TEXT PRIMARY KEY,
    kind          TEXT NOT NULL CHECK (kind IN ('backup','sync','restore','dr_restore','prune')),
    trigger       TEXT NOT NULL CHECK (trigger IN ('manual','scheduled')),
    status        TEXT NOT NULL CHECK (status IN ('running','success','partial','failed')),
    started_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    finished_at   DATETIME,
    stacks_total  INTEGER NOT NULL DEFAULT 0,
    stacks_ok     INTEGER NOT NULL DEFAULT 0,
    stacks_failed INTEGER NOT NULL DEFAULT 0,
    bytes_added   INTEGER,
    error_message TEXT
);

CREATE INDEX IF NOT EXISTS idx_backup_runs_started_at ON backup_runs(started_at);
CREATE INDEX IF NOT EXISTS idx_backup_runs_kind ON backup_runs(kind);

CREATE TABLE IF NOT EXISTS backup_run_items (
    id            TEXT PRIMARY KEY,
    run_id        TEXT NOT NULL,
    stack_id      TEXT NOT NULL,
    status        TEXT NOT NULL CHECK (status IN ('skipped','success','failed')),
    snapshot_id   TEXT,
    stop_applied  BOOLEAN NOT NULL DEFAULT FALSE,
    duration_ms   INTEGER,
    error_message TEXT,
    FOREIGN KEY (run_id) REFERENCES backup_runs(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_backup_run_items_run_id ON backup_run_items(run_id);
CREATE INDEX IF NOT EXISTS idx_backup_run_items_stack_id ON backup_run_items(stack_id);
`,
	},
	{
		Version: 9,
		Name:    "action_log_denormalized",
		SQL: `
-- action_log becomes a denormalized, append-only audit record: user_id and
-- stack_id are no longer foreign keys to users/stacks. Both FKs were
-- ON DELETE CASCADE, so deleting a user or a stack silently erased the
-- history of what they did -- the opposite of what an audit log is for.
-- Sentinel actor labels such as "anonymous" (AUTH_DISABLED mode) or "system"
-- (background jobs) are legitimate values here, not placeholders that need
-- to resolve to a real row, so existing data is copied verbatim.
--
-- NOTE (agent-os-xzq): the rename-old/create-new-under-the-old-name/drop-old
-- ordering below is UNSAFE for any table with an incoming foreign key -- see
-- the "Table rebuilds in SQLite" comment at the top of this file for why
-- (SQLite silently rewrites the child's FK text on the rename, then the drop
-- leaves it pointing at a table that no longer exists). It is safe HERE, and
-- only here, because nothing references action_log. DECISION: left as-is;
-- rewriting a migration that has already run in the field is a strictly
-- worse risk than a comment.
ALTER TABLE action_log RENAME TO action_log_v8;

CREATE TABLE action_log (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL,
	stack_id TEXT,
	action TEXT NOT NULL,
	detail TEXT,
	created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

INSERT INTO action_log (id, user_id, stack_id, action, detail, created_at)
SELECT id, user_id, stack_id, action, detail, created_at
FROM action_log_v8;

DROP TABLE action_log_v8;

CREATE INDEX IF NOT EXISTS idx_action_log_user_id ON action_log(user_id);
CREATE INDEX IF NOT EXISTS idx_action_log_stack_id ON action_log(stack_id);
CREATE INDEX IF NOT EXISTS idx_action_log_created_at ON action_log(created_at);
`,
	},
	{
		Version: 10,
		Name:    "action_log_request_id",
		SQL: `
-- Carries the per-request ID (see middleware.RequestID) onto the audit row, so
-- a 500 in the HTTP log can be joined to the action it produced. Nullable: rows
-- written before this migration, and by background jobs that serve no request,
-- legitimately have none.
ALTER TABLE action_log ADD COLUMN request_id TEXT;

CREATE INDEX IF NOT EXISTS idx_action_log_request_id ON action_log(request_id);
`,
	},
	{
		Version: 11,
		Name:    "history_retention_settings",
		SQL: `
-- Retention for the two history tables that previously grew without bound.
-- Defaults match max_log_retention_days so all three behave the same; the
-- floor is enforced in code (database.RetentionDays), not here, so an operator
-- editing the row directly cannot bypass it either.
INSERT OR IGNORE INTO settings (key, value) VALUES ('max_update_history_retention_days', '90');
INSERT OR IGNORE INTO settings (key, value) VALUES ('max_backup_history_retention_days', '90');

-- update_history was only ever queried by completed_at through a full scan.
CREATE INDEX IF NOT EXISTS idx_update_history_completed_at ON update_history(completed_at);
`,
	},
	{
		Version: 12,
		Name:    "backup_runs_interrupted_status",
		SQL: `
-- backup_runs.status gains 'interrupted', distinct from 'failed' (agent-os-pid).
-- A run whose process crashed, or whose database was restored from a snapshot
-- taken mid-run, never reported a real outcome -- it may well have SUCCEEDED
-- on the original instance. Reusing 'failed' would tell an operator who just
-- recovered from an outage, in the dashboard's most prominent badge, that
-- their backup failed when it did not. SQLite has no ALTER COLUMN for CHECK
-- constraints, so widening the allowed set means rebuilding the table.
--
-- This rebuild is more involved than migration 9's (action_log, which has no
-- incoming foreign key). backup_run_items.run_id is
-- FOREIGN KEY (run_id) REFERENCES backup_runs(id) ON DELETE CASCADE, and two
-- separate hazards were found and verified empirically before writing this:
--
--  1. Renaming backup_runs itself (migration 9's rename-old / create-new-
--     under-the-old-name / drop-old pattern) makes SQLite rewrite
--     backup_run_items' stored FK text to point at the renamed name; dropping
--     that renamed table then leaves the FK referencing a name that no
--     longer exists, so every subsequent INSERT into backup_run_items fails
--     with "no such table". Avoided here by renaming the NEW table INTO the
--     original "backup_runs" name instead, so backup_run_items' FK text
--     never changes.
--  2. Even with that fixed, DROP TABLE backup_runs while backup_run_items
--     still exists and still holds rows referencing it CASCADE-DELETES those
--     rows during the drop -- but only when the DROP runs inside an explicit
--     transaction with foreign_keys enforcement on, which is exactly how
--     RunMigrations executes every migration (one multi-statement Exec
--     inside a tx). Auto-committing statement-by-statement, as in an ad hoc
--     shell/probe, does NOT reproduce this; it only shows up under the real
--     migration-runner execution path, which is why it is called out here
--     explicitly and pinned by a test that runs migrations for real rather
--     than only inspecting the resulting schema.
--
-- The fix for #2: detach backup_run_items' data into a plain, constraint-free
-- table BEFORE backup_runs is touched at all, then drop backup_run_items
-- itself (dropping a CHILD table is never a cascade hazard) before dropping
-- backup_runs. By the time backup_runs is dropped, no table with a live FK
-- to it exists, so there is nothing to cascade into.
CREATE TABLE backup_run_items_v11 AS SELECT * FROM backup_run_items;

CREATE TABLE backup_runs_new (
    id            TEXT PRIMARY KEY,
    kind          TEXT NOT NULL CHECK (kind IN ('backup','sync','restore','dr_restore','prune')),
    trigger       TEXT NOT NULL CHECK (trigger IN ('manual','scheduled')),
    status        TEXT NOT NULL CHECK (status IN ('running','success','partial','failed','interrupted')),
    started_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    finished_at   DATETIME,
    stacks_total  INTEGER NOT NULL DEFAULT 0,
    stacks_ok     INTEGER NOT NULL DEFAULT 0,
    stacks_failed INTEGER NOT NULL DEFAULT 0,
    bytes_added   INTEGER,
    error_message TEXT
);

INSERT INTO backup_runs_new (id, kind, trigger, status, started_at, finished_at, stacks_total, stacks_ok, stacks_failed, bytes_added, error_message)
SELECT id, kind, trigger, status, started_at, finished_at, stacks_total, stacks_ok, stacks_failed, bytes_added, error_message
FROM backup_runs;

DROP TABLE backup_run_items;
DROP TABLE backup_runs;

ALTER TABLE backup_runs_new RENAME TO backup_runs;

CREATE TABLE backup_run_items (
    id            TEXT PRIMARY KEY,
    run_id        TEXT NOT NULL,
    stack_id      TEXT NOT NULL,
    status        TEXT NOT NULL CHECK (status IN ('skipped','success','failed')),
    snapshot_id   TEXT,
    stop_applied  BOOLEAN NOT NULL DEFAULT FALSE,
    duration_ms   INTEGER,
    error_message TEXT,
    FOREIGN KEY (run_id) REFERENCES backup_runs(id) ON DELETE CASCADE
);

INSERT INTO backup_run_items (id, run_id, stack_id, status, snapshot_id, stop_applied, duration_ms, error_message)
SELECT id, run_id, stack_id, status, snapshot_id, stop_applied, duration_ms, error_message
FROM backup_run_items_v11;

DROP TABLE backup_run_items_v11;

CREATE INDEX IF NOT EXISTS idx_backup_runs_started_at ON backup_runs(started_at);
CREATE INDEX IF NOT EXISTS idx_backup_runs_kind ON backup_runs(kind);
CREATE INDEX IF NOT EXISTS idx_backup_run_items_run_id ON backup_run_items(run_id);
CREATE INDEX IF NOT EXISTS idx_backup_run_items_stack_id ON backup_run_items(stack_id);
`,
	},
	{
		Version: 13,
		Name:    "users_username_nocase_unique",
		// Usernames become case-insensitive at the DB layer (agent-os-tmo).
		// Without this, database.GetUserByUsername compares under SQLite's
		// default BINARY collation, so "Admin" and "admin" are distinct
		// accounts -- indistinguishable in most UI, and (unlike the login
		// rate limiter's normalizeAccount, which already folds case for a
		// different reason, see middleware/ratelimit.go) not what the DB
		// itself enforces.
		//
		// This is an index, not a users-table rebuild, deliberately: users
		// and sessions are the two tables where a botched migration means
		// nobody can log in at all, and sessions.user_id has a live
		// ON DELETE CASCADE FK to users(id) (migrations.go v1) that would
		// hit the same two hazards migration 12's comment documents if users
		// were dropped/renamed. A NOCASE index sidesteps both -- verified
		// empirically (agent-os-tmo) that (a) the index enforces on INSERT
		// regardless of the inserting statement's own collation, (b) a query
		// with `COLLATE NOCASE` on the predicate uses the index (EXPLAIN
		// QUERY PLAN: SEARCH ... USING INDEX idx_users_username_nocase), and
		// (c) the pre-existing binary-collation UNIQUE on the column does
		// not conflict with it.
		//
		// PreCheck (below) is required, not optional: creating this index
		// directly against a database that already holds two usernames
		// differing only by case fails with a bare "UNIQUE constraint
		// failed", naming no rows -- exactly the "dying on a unique index"
		// outcome this migration must not produce. PreCheck runs first and
		// aborts with the actual colliding usernames named, leaving schema
		// untouched, so an operator can resolve it by hand.
		PreCheck: checkNoCaseCollidingUsernames,
		SQL: `
CREATE UNIQUE INDEX IF NOT EXISTS idx_users_username_nocase ON users(username COLLATE NOCASE);
`,
	},
	{
		Version: 14,
		Name:    "schedule_settings",
		SQL: `
-- Defaults for the scheduled-update window (agent-os-mtbo). 'immediate'
-- reproduces today's behaviour exactly: updates apply as soon as they are
-- approved, and the time/days rows are inert until the mode is changed, so
-- upgrading an existing install changes nothing until an operator opts in.
--
-- INSERT OR IGNORE, not INSERT OR REPLACE: an operator who has already set a
-- window must keep it across every subsequent restart. Unlike the backup
-- settings, these three have no environment-variable fallback to shadow --
-- nothing in internal/config reads an UPDATE_APPLY_* variable -- so seeding
-- them cannot make an env var silently dead the way seeding a backup_ key
-- would (services.resolveIntSetting prefers a non-empty DB row over the env).
INSERT OR IGNORE INTO settings (key, value) VALUES ('update_apply_mode', 'immediate');
INSERT OR IGNORE INTO settings (key, value) VALUES ('update_apply_time', '03:00');
INSERT OR IGNORE INTO settings (key, value) VALUES ('update_apply_days', '0,1,2,3,4,5,6');
`,
	},
	{
		Version: 15,
		Name:    "update_history_timestamps_utc",
		// Rewrite update_history timestamps that were stored with the
		// server's local offset (agent-os-lmbn). Every write now goes through
		// database.canonicalTimestamp, but rows written before that fix still
		// hold e.g. '2026-03-01T00:30:00+02:00'. Both columns are ORDERed and
		// compared as TEXT, so a mixed table keeps mis-sorting until retention
		// prunes the old rows -- which can take months.
		//
		// Pure SQL, no Go loop: strftime handles +02:00, -05:00 and Z. It does
		// NOT have to agree with the Go-side chokepoint's RFC3339 parser, and
		// deliberately does not -- see canonicalTimestamp's comment in
		// update_history.go. The two act at different times on different
		// populations. What they share is the rule that neither may destroy a
		// value it cannot interpret, which is what the two guards below
		// enforce.
		//
		// GUARD 1, `strftime(...) IS NOT NULL` -- MANDATORY, not defensive.
		// Without it, strftime on an uninterpretable value returns NULL and
		// the UPDATE writes that NULL with err=nil and rowsAffected=1: silent
		// data loss (OBSERVED). Worse, it is not merely lost. retention.go's
		// deleteOldUpdateHistoryStmt selects `WHERE completed_at IS NOT NULL
		// AND completed_at < datetime(...)`, so a row whose completed_at was
		// NULLed is never pruned again -- the unguarded migration would make
		// the row immortal as well as empty.
		//
		// GUARD 2, `NOT GLOB '*Z'` -- skips rows already canonical, which
		// makes this a no-op on the common case and, more importantly, keeps
		// a sub-second value byte-identical: strftime's '%S' truncates, so
		// '2026-02-28T23:30:00.123Z' would come back as
		// '2026-02-28T23:30:00Z' (OBSERVED). GLOB, never LIKE: SQLite's LIKE
		// is case-insensitive, so '...00z' LIKE '%Z' is TRUE and a LIKE guard
		// would skip a lowercase-z row that Go's RFC3339 rejects (OBSERVED).
		// GLOB is case-sensitive, so such a row falls through to the rewrite
		// and is corrected.
		//
		// Guard 2 also decides the NULL case, rather than leaving it to
		// luck: `NULL NOT GLOB '*Z'` evaluates to NULL, which is falsy as a
		// WHERE predicate, so a row with no completed_at is skipped
		// (OBSERVED). The explicit `IS NOT NULL` in front of it is therefore
		// belt-and-braces, and is kept for readability.
		//
		// The '%S' in the format string is FIXED WIDTH, and that is the
		// point of it rather than a limitation to apologise for: these
		// columns are ORDERed and compared as text, so a variable-width
		// spelling breaks sorting inside a single second. canonicalTimestamp
		// truncates to the second for exactly the same reason, so both halves
		// of this fix emit the same shape. ('%f' would stamp a '.000' on
		// every row and reintroduce the width problem it looks like it
		// solves.)
		//
		// KNOWN AND ACCEPTED GAP, recorded so it is not mistaken for
		// coverage: guard 2 skips a row ALREADY ending in Z, including a
		// sub-second one such as '2026-02-28T23:30:00.120Z'. Such a row keeps
		// its trailing fraction and therefore still does not text-sort
		// correctly against whole-second rows in its own second. It is left
		// alone deliberately -- rewriting it is a data-touching edit whose
		// only beneficiary is a row shape this application has never written,
		// since every writer goes through canonicalTimestamp and emits whole
		// seconds. A row like that can only come from an external writer or a
		// hand-edited database, the same population as the unparseable rows
		// guard 1 protects.
		//
		// Idempotent by construction: every row this touches ends in an
		// uppercase Z, so guard 2 excludes it from any later run. Migrations
		// are also recorded by version and never re-run.
		SQL: `
UPDATE update_history
SET started_at = strftime('%Y-%m-%dT%H:%M:%SZ', started_at)
WHERE started_at IS NOT NULL
  AND started_at NOT GLOB '*Z'
  AND strftime('%Y-%m-%dT%H:%M:%SZ', started_at) IS NOT NULL;

UPDATE update_history
SET completed_at = strftime('%Y-%m-%dT%H:%M:%SZ', completed_at)
WHERE completed_at IS NOT NULL
  AND completed_at NOT GLOB '*Z'
  AND strftime('%Y-%m-%dT%H:%M:%SZ', completed_at) IS NOT NULL;
`,
	},
	{
		Version: 16,
		Name:    "backup_runs_verify_kind",
		SQL: `
-- backup_runs.kind gains 'verify' (agent-os-j1jw): repository integrity
-- verification is a sixth durable run kind alongside backup/sync/restore/
-- dr_restore/prune, and services.RunKindVerify writes that string. Without
-- this the INSERT in LaunchVerify fails the CHECK constraint at runtime.
--
-- SQLite still has no ALTER COLUMN for CHECK constraints, so this is another
-- full rebuild of backup_runs. It follows migration 12's recipe exactly and
-- for exactly the reasons documented there -- read that comment first; the
-- two hazards it names (SQLite rewriting backup_run_items' FK text on a
-- RENAME, and the FK CASCADE firing during DROP TABLE inside the migration
-- runner's transaction) are properties of this table pair, not of that one
-- migration, so they apply here unchanged. Only the CHECK list differs.
--
-- Note there are now three "kind IN (...)" spellings in this file (v11's
-- original CREATE, v12's rebuild, and this one). They are sequential history,
-- not three live constraints: each rebuild replaces the table the previous
-- one left behind, so the constraint in force after a full migration run is
-- this one. Neither earlier migration is edited -- editing applied history
-- would leave already-migrated databases on a schema no migration describes.
CREATE TABLE backup_run_items_v16 AS SELECT * FROM backup_run_items;

CREATE TABLE backup_runs_new (
    id            TEXT PRIMARY KEY,
    kind          TEXT NOT NULL CHECK (kind IN ('backup','sync','restore','dr_restore','prune','verify')),
    trigger       TEXT NOT NULL CHECK (trigger IN ('manual','scheduled')),
    status        TEXT NOT NULL CHECK (status IN ('running','success','partial','failed','interrupted')),
    started_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    finished_at   DATETIME,
    stacks_total  INTEGER NOT NULL DEFAULT 0,
    stacks_ok     INTEGER NOT NULL DEFAULT 0,
    stacks_failed INTEGER NOT NULL DEFAULT 0,
    bytes_added   INTEGER,
    error_message TEXT
);

INSERT INTO backup_runs_new (id, kind, trigger, status, started_at, finished_at, stacks_total, stacks_ok, stacks_failed, bytes_added, error_message)
SELECT id, kind, trigger, status, started_at, finished_at, stacks_total, stacks_ok, stacks_failed, bytes_added, error_message
FROM backup_runs;

DROP TABLE backup_run_items;
DROP TABLE backup_runs;

ALTER TABLE backup_runs_new RENAME TO backup_runs;

CREATE TABLE backup_run_items (
    id            TEXT PRIMARY KEY,
    run_id        TEXT NOT NULL,
    stack_id      TEXT NOT NULL,
    status        TEXT NOT NULL CHECK (status IN ('skipped','success','failed')),
    snapshot_id   TEXT,
    stop_applied  BOOLEAN NOT NULL DEFAULT FALSE,
    duration_ms   INTEGER,
    error_message TEXT,
    FOREIGN KEY (run_id) REFERENCES backup_runs(id) ON DELETE CASCADE
);

INSERT INTO backup_run_items (id, run_id, stack_id, status, snapshot_id, stop_applied, duration_ms, error_message)
SELECT id, run_id, stack_id, status, snapshot_id, stop_applied, duration_ms, error_message
FROM backup_run_items_v16;

DROP TABLE backup_run_items_v16;

CREATE INDEX IF NOT EXISTS idx_backup_runs_started_at ON backup_runs(started_at);
CREATE INDEX IF NOT EXISTS idx_backup_runs_kind ON backup_runs(kind);
CREATE INDEX IF NOT EXISTS idx_backup_run_items_run_id ON backup_run_items(run_id);
CREATE INDEX IF NOT EXISTS idx_backup_run_items_stack_id ON backup_run_items(stack_id);
`,
	},
	{
		Version: 17,
		Name:    "docker_cleanup_runs",
		SQL: `
-- Docker image cleanup gets its own run table (agent-os-fn7x), NOT a seventh
-- backup_runs.kind. backup_runs is semantically about restic backups, and its
-- kind column carries a CHECK constraint SQLite cannot alter in place -- which
-- is why migration 16 had to DROP and recreate both backup_runs and
-- backup_run_items just to add 'verify'. This table deliberately carries no
-- CHECK-constrained kind column, so a future cleanup kind costs an INSERT
-- rather than a table rebuild.
--
-- min_age_hours is recorded per row rather than read back from the live
-- policy: a history entry has to stay interpretable after the policy changes,
-- and "why did this run remove so much" is unanswerable without the age floor
-- the run actually applied.
CREATE TABLE IF NOT EXISTS docker_cleanup_runs (
    id                    TEXT PRIMARY KEY,
    trigger               TEXT NOT NULL,
    status                TEXT NOT NULL,
    started_at            DATETIME NOT NULL,
    finished_at           DATETIME,
    images_deleted        INTEGER NOT NULL DEFAULT 0,
    bytes_reclaimed       INTEGER NOT NULL DEFAULT 0,
    cache_bytes_reclaimed INTEGER NOT NULL DEFAULT 0,
    min_age_hours         INTEGER NOT NULL,
    error_message         TEXT
);

-- The history view is newest-first over started_at, the same access pattern
-- idx_backup_runs_started_at exists for.
CREATE INDEX IF NOT EXISTS idx_docker_cleanup_runs_started_at ON docker_cleanup_runs(started_at);
`,
	},
	{
		Version: 18,
		Name:    "cached_updates_stack_context",
		SQL: `
-- agent-os-zt0h. The Updates tab reads cached_updates, not the live scan, so
-- the scan's "stack lookup failed" flag and compose's own working_dir /
-- config_files labels have to be stored to reach it. Without the flag an empty
-- stack_id cannot tell "not managed by Capstan" from "the stacks table could
-- not be read". The defaults describe a row written before this migration:
-- not known to have failed, no path recorded, which the UI already words as
-- "Compose did not record this project's directory" until the next scan
-- rewrites the table.
ALTER TABLE cached_updates ADD COLUMN stack_lookup_failed BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE cached_updates ADD COLUMN compose_working_dir TEXT NOT NULL DEFAULT '';
ALTER TABLE cached_updates ADD COLUMN compose_config_files TEXT NOT NULL DEFAULT '';
`,
	},
	{
		Version: 19,
		Name:    "backup_runs_skipped_status",
		SQL: `
-- backup_runs.status gains 'skipped' (agent-os-4i7r): a scheduled backup that
-- never started because the backup engine was unavailable or another backup,
-- sync or restore held the lock now leaves a row in the history instead of a
-- log line only. It is distinct from 'failed' because nothing went wrong with
-- a backup; one simply did not run.
--
-- Another full rebuild of backup_runs, following migration 12's recipe exactly
-- and for the reasons documented there (read that comment first). The
-- CREATE TABLE below is migration 16's, with only the status CHECK list
-- widened; every column, default and the kind CHECK are unchanged, and the
-- same four indexes are recreated. backup_run_items is rebuilt unchanged.
CREATE TABLE backup_run_items_v19 AS SELECT * FROM backup_run_items;

CREATE TABLE backup_runs_new (
    id            TEXT PRIMARY KEY,
    kind          TEXT NOT NULL CHECK (kind IN ('backup','sync','restore','dr_restore','prune','verify')),
    trigger       TEXT NOT NULL CHECK (trigger IN ('manual','scheduled')),
    status        TEXT NOT NULL CHECK (status IN ('running','success','partial','failed','interrupted','skipped')),
    started_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    finished_at   DATETIME,
    stacks_total  INTEGER NOT NULL DEFAULT 0,
    stacks_ok     INTEGER NOT NULL DEFAULT 0,
    stacks_failed INTEGER NOT NULL DEFAULT 0,
    bytes_added   INTEGER,
    error_message TEXT
);

INSERT INTO backup_runs_new (id, kind, trigger, status, started_at, finished_at, stacks_total, stacks_ok, stacks_failed, bytes_added, error_message)
SELECT id, kind, trigger, status, started_at, finished_at, stacks_total, stacks_ok, stacks_failed, bytes_added, error_message
FROM backup_runs;

DROP TABLE backup_run_items;
DROP TABLE backup_runs;

ALTER TABLE backup_runs_new RENAME TO backup_runs;

CREATE TABLE backup_run_items (
    id            TEXT PRIMARY KEY,
    run_id        TEXT NOT NULL,
    stack_id      TEXT NOT NULL,
    status        TEXT NOT NULL CHECK (status IN ('skipped','success','failed')),
    snapshot_id   TEXT,
    stop_applied  BOOLEAN NOT NULL DEFAULT FALSE,
    duration_ms   INTEGER,
    error_message TEXT,
    FOREIGN KEY (run_id) REFERENCES backup_runs(id) ON DELETE CASCADE
);

INSERT INTO backup_run_items (id, run_id, stack_id, status, snapshot_id, stop_applied, duration_ms, error_message)
SELECT id, run_id, stack_id, status, snapshot_id, stop_applied, duration_ms, error_message
FROM backup_run_items_v19;

DROP TABLE backup_run_items_v19;

CREATE INDEX IF NOT EXISTS idx_backup_runs_started_at ON backup_runs(started_at);
CREATE INDEX IF NOT EXISTS idx_backup_runs_kind ON backup_runs(kind);
CREATE INDEX IF NOT EXISTS idx_backup_run_items_run_id ON backup_run_items(run_id);
CREATE INDEX IF NOT EXISTS idx_backup_run_items_stack_id ON backup_run_items(stack_id);
`,
	},
	{
		Version: 20,
		Name:    "secrets_bound_ciphertext",
		// A marker: no schema changes. The data change is ReencryptSecrets,
		// which needs the encryptor and runs every boot (agent-os-n4ca.7).
		// The version exists for the forward-version guard in RunMigrations.
		// A binary from before this version reads an encrypted
		// restic_repository or rclone_remote as a plaintext value (its
		// GetSetting does not decrypt those keys), so that binary must refuse
		// to start against this database rather than hand restic a repository
		// string it never wrote. What restic then does with
		// "$capstan$v2$..." is not tested: inferred from the value having no
		// backend prefix restic knows, which restic treats as a local path.
		SQL: `SELECT 1;`,
	},
	{
		Version: 21,
		Name:    "update_history_skipped_status",
		SQL: `
-- update_history.status gains 'skipped' (agent-os-z91e.32): an auto-update a
-- pass never started (its deadline or shutdown came first) or skipped because
-- another operation held the stack now leaves a row in the Updates history
-- instead of only a note in update_apply_last_error. It is distinct from
-- 'failed' because nothing went wrong with the update; it did not run.
--
-- A full rebuild, as SQLite cannot widen a CHECK in place. Nothing holds a
-- foreign key to update_history, so migration 12's child-table hazards do not
-- apply, but the safe ordering (create _new, copy, drop, rename INTO the name)
-- is used anyway so the recipe stays the one documented at the top of this
-- file. The CREATE TABLE below is migration 3's with only the status CHECK
-- list widened, and all six indexes are recreated (five from migration 3,
-- idx_update_history_completed_at from migration 11).
CREATE TABLE update_history_new (
    id TEXT PRIMARY KEY,
    container_id TEXT NOT NULL,
    container_name TEXT NOT NULL,
    stack_id TEXT,
    stack_name TEXT,
    image TEXT NOT NULL,
    old_digest TEXT,
    new_digest TEXT,
    old_image_ref TEXT,
    new_image_ref TEXT,
    status TEXT NOT NULL CHECK (status IN ('pending', 'success', 'failed', 'paused', 'skipped')),
    trigger TEXT NOT NULL CHECK (trigger IN ('manual', 'auto')),
    started_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    completed_at DATETIME,
    duration_ms INTEGER,
    error_message TEXT
);

INSERT INTO update_history_new (id, container_id, container_name, stack_id, stack_name, image, old_digest, new_digest, old_image_ref, new_image_ref, status, trigger, started_at, completed_at, duration_ms, error_message)
SELECT id, container_id, container_name, stack_id, stack_name, image, old_digest, new_digest, old_image_ref, new_image_ref, status, trigger, started_at, completed_at, duration_ms, error_message
FROM update_history;

DROP TABLE update_history;

ALTER TABLE update_history_new RENAME TO update_history;

CREATE INDEX IF NOT EXISTS idx_update_history_container_id ON update_history(container_id);
CREATE INDEX IF NOT EXISTS idx_update_history_stack_id ON update_history(stack_id);
CREATE INDEX IF NOT EXISTS idx_update_history_status ON update_history(status);
CREATE INDEX IF NOT EXISTS idx_update_history_trigger ON update_history(trigger);
CREATE INDEX IF NOT EXISTS idx_update_history_started_at ON update_history(started_at);
CREATE INDEX IF NOT EXISTS idx_update_history_completed_at ON update_history(completed_at);
`,
	},
	{
		Version: 22,
		Name:    "update_history_paused_completed_at",
		SQL: `
-- A 'paused' row (a policy paused after three failed auto-updates) was
-- written with no completed_at (agent-os-z91e.46). Retention and the manual
-- clear both delete by completed_at, so those rows could never be deleted.
-- The scheduler now writes completed_at = started_at, as on a 'skipped' row;
-- this gives existing paused rows the same value. Only 'paused': a 'pending'
-- row with no completed_at is a run in flight and must stay incomplete.
UPDATE update_history SET completed_at = started_at
 WHERE status = 'paused' AND completed_at IS NULL;
`,
	},
	{
		Version: 23,
		Name:    "sessions_action_log_utc_instants",
		// Data only, no schema change (agent-os-6exk). Rows written before
		// the fix hold the driver's t.String() spelling in the server's local
		// zone; new writes use storedInstant's fixed-width UTC spelling. These
		// columns are compared and ORDERed as text, so a mixed table
		// mis-sorts until every old row is rewritten. See
		// tStringToStoredInstantSQL for the guards. sessions.created_at is
		// not compared anywhere, and is rewritten only so one table holds one
		// spelling.
		SQL: tStringToStoredInstantSQL("sessions", "expires_at") +
			tStringToStoredInstantSQL("sessions", "created_at") +
			tStringToStoredInstantSQL("action_log", "created_at"),
	},
	{
		Version: 24,
		Name:    "docker_cleanup_runs_categories",
		SQL: `
-- Automatic cleanup gains per-category switches (D98-A, agent-os-8hdg), so a
-- run row records which categories it acted on and what each removed.
-- Additive columns with defaults: an older binary that does not know them
-- keeps reading and writing the table. The categories default is true for
-- every existing row, because every run before this removed exactly dangling
-- images and build cache. status gains 'skipped' with no rebuild: migration 17
-- gave the column no CHECK constraint.
ALTER TABLE docker_cleanup_runs ADD COLUMN categories TEXT NOT NULL DEFAULT 'dangling_images,build_cache';
ALTER TABLE docker_cleanup_runs ADD COLUMN containers_deleted INTEGER NOT NULL DEFAULT 0;
ALTER TABLE docker_cleanup_runs ADD COLUMN volumes_deleted INTEGER NOT NULL DEFAULT 0;
ALTER TABLE docker_cleanup_runs ADD COLUMN networks_deleted INTEGER NOT NULL DEFAULT 0;
ALTER TABLE docker_cleanup_runs ADD COLUMN other_bytes_reclaimed INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		Version: 25,
		Name:    "directories_git_push_enabled",
		SQL: `
-- Per-directory switch for the user-initiated "commit and push" action
-- (agent-os-k81p). Off by default, so every existing install stays read-only
-- until someone with a session turns it on. Additive column with a default: a binary older
-- than this migration needs CAPSTAN_ALLOW_SCHEMA_DOWNGRADE=1 to start on the
-- migrated database, and then ignores the column.
ALTER TABLE directories ADD COLUMN git_push_enabled INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		Version: 26,
		Name:    "backup_run_items_unreadable",
		SQL: `
-- A backup item records whether its snapshot is partial (agent-os-95dk,
-- agent-os-fmeu). unreadable_count NULL means a complete snapshot; a number
-- means restic wrote the snapshot without that many unreadable paths (0 when
-- restic named none). unreadable_paths is a JSON array of the paths, as restic
-- reported them, up to a cap; NULL when none were stored. Retention uses the
-- count to keep the newest complete snapshot; restore uses the paths to keep
-- --delete off files the snapshot never held.
ALTER TABLE backup_run_items ADD COLUMN unreadable_count INTEGER;
ALTER TABLE backup_run_items ADD COLUMN unreadable_paths TEXT;
-- partial_marked is 1 once the repository holds no UNTAGGED copy of the
-- item's partial snapshot: it carries the capstan-partial tag, or it is gone.
-- 0 means the self-healing pass still has to tag it (review MUST-D1). Every
-- backfilled sufn-era partial starts at 0.
ALTER TABLE backup_run_items ADD COLUMN partial_marked INTEGER NOT NULL DEFAULT 0;

-- Backfill items written since agent-os-sufn from their note, and ONLY when a
-- note segment (notes are joined with "; ") is one of the two exact sentences
-- unreadableNote writes. Anything else stays NULL, read as complete: before
-- sufn a partial backup failed its item, so a success item without the
-- sentence is a complete snapshot. The paths stay NULL: the note quotes and
-- truncates them, so they cannot be read back exactly.
UPDATE backup_run_items
SET unreadable_count = CAST(substr(
		substr(error_message, instr('; ' || error_message, '; snapshot saved without ') + 23),
		1,
		instr(substr(error_message, instr('; ' || error_message, '; snapshot saved without ') + 23), ' unreadable path(s): ') - 1
	) AS INTEGER)
WHERE status = 'success'
  AND COALESCE(snapshot_id, '') <> ''
  AND instr('; ' || error_message, '; snapshot saved without ') > 0
  AND instr(substr(error_message, instr('; ' || error_message, '; snapshot saved without ') + 23), ' unreadable path(s): ') > 1
  AND substr(
		substr(error_message, instr('; ' || error_message, '; snapshot saved without ') + 23),
		1,
		instr(substr(error_message, instr('; ' || error_message, '; snapshot saved without ') + 23), ' unreadable path(s): ') - 1
	) NOT GLOB '*[^0-9]*';

UPDATE backup_run_items
SET unreadable_count = 0
WHERE status = 'success'
  AND COALESCE(snapshot_id, '') <> ''
  AND unreadable_count IS NULL
  AND instr('; ' || error_message || '; ', '; snapshot saved, but restic could not read some files and named none; ') > 0;
`,
	},
	{
		Version: 27,
		Name:    "backup_schedule_enabled",
		SQL:     backupScheduleEnabledSQL(),
	},
}

// backupScheduleEnabledSQL is migration 27 (agent-os-27xld): scheduled backups
// run only at a set time on chosen days, and gain an on/off switch,
// backup_schedule_enabled. The old interval mode is gone.
//
// It reads only the stored rows, so it writes the switch only where they alone
// decide what the old code did:
//
//	R1 mode 'scheduled'                       -> on; time and days kept
//	R2 mode not 'scheduled', interval > 0     -> on, at 02:00 every day
//	R3 mode stored and not 'scheduled',
//	   interval <= 0                          -> off
//
// Everything else writes nothing. That includes "no rows", and an interval of
// 0 with no stored mode, where BACKUP_SCHEDULE_MODE could still have chosen
// scheduled mode. For those, services.resolveScheduleEnabled resolves the old
// keys exactly as the old code did, DB over env over default, so they keep
// what they had. The old rows are left in place for that fallback, and so a
// downgraded binary still finds them.
//
// The interval patterns are narrower than strconv.Atoi, which the old code
// used: a value they do not match (such as "+5") falls through to that same
// fallback rather than being guessed at here. The length cap keeps a value
// Atoi would reject as out of range out of R2.
//
// Time and days are written before the switch, and only while no switch row
// exists, so a re-run cannot move an operator's chosen time.
func backupScheduleEnabledSQL() string {
	const (
		interval = `(SELECT value FROM settings WHERE key = 'backup_schedule_interval')`
		mode     = `COALESCE((SELECT value FROM settings WHERE key = 'backup_schedule_mode'), '')`
		noSwitch = `NOT EXISTS (SELECT 1 FROM settings WHERE key = 'backup_schedule_enabled')`
	)
	r1 := mode + ` = 'scheduled'`
	r2 := mode + ` <> 'scheduled'` +
		` AND ` + interval + ` GLOB '[0-9]*'` +
		` AND ` + interval + ` NOT GLOB '*[^0-9]*'` +
		` AND length(` + interval + `) <= 9` +
		` AND CAST(` + interval + ` AS INTEGER) > 0`
	r3 := mode + ` NOT IN ('', 'scheduled')` +
		` AND (` + interval + ` GLOB '[0-9]*' OR ` + interval + ` GLOB '-[0-9]*')` +
		` AND substr(` + interval + `, 2) NOT GLOB '*[^0-9]*'` +
		` AND length(` + interval + `) <= 9` +
		` AND CAST(` + interval + ` AS INTEGER) <= 0`

	upsertForR2 := func(key, value string) string {
		return `INSERT INTO settings (key, value) SELECT '` + key + `', '` + value + `'` +
			` WHERE ` + noSwitch + ` AND ` + r2 +
			` ON CONFLICT(key) DO UPDATE SET value = excluded.value;` + "\n"
	}
	return upsertForR2("backup_schedule_time", "02:00") +
		upsertForR2("backup_schedule_days", "0,1,2,3,4,5,6") +
		`INSERT INTO settings (key, value)` +
		` SELECT 'backup_schedule_enabled', CASE WHEN (` + r1 + `) OR (` + r2 + `) THEN 'true' ELSE 'false' END` +
		` WHERE (` + r1 + `) OR (` + r2 + `) OR (` + r3 + `)` +
		` ON CONFLICT(key) DO NOTHING;` + "\n"
}

// ReencryptSecrets rewrites every stored secret that is not yet in the v2
// format (see services.TokenEncryptor) as v2, bound to its column and row, and
// returns how many it rewrote (agent-os-n4ca.7).
//
// What it converts: v1 and legacy ciphertexts under the strict sensitive
// settings keys and in directories.git_https_token; plaintext under
// plaintextTolerantSettingKeys (written before those keys were encrypted, or
// while no key was configured). Values already in v2 are skipped, so running
// it again rewrites nothing.
//
// Safety, because a wrong rewrite here makes a credential unreadable:
//   - One transaction. An interrupted run rolls back and every value stays in
//     its previous, still-readable format; the next boot redoes the work.
//   - Each new value is decrypted again and compared before it is written, so
//     nothing is stored that does not round-trip.
//   - Each UPDATE matches the old value too (compare-and-swap), so a row that
//     changed underneath is left alone instead of overwritten.
//   - A value that cannot be decrypted (STORAGE_KEY rotated) is left exactly as
//     it is and logged by its key or path only: never the error, which can
//     carry crypto output (see services/backup_config.go,
//     ErrResticPasswordUnreadable).
//
// With no encryption key it does nothing.
func (d *DB) ReencryptSecrets() (int, error) {
	if _, err := d.encryptor.Encrypt("probe", "reencrypt-probe"); errors.Is(err, ErrEncryptionUnavailable) {
		return 0, nil
	}

	type pending struct {
		location string // a settings key or a directory path
		stored   string
		aad      string
		tolerant bool
	}

	tx, err := d.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin re-encrypt: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // After a successful Commit this is sql.ErrTxDone by design; on an error path the error being returned is the one that matters.

	// Rows are read in full before any UPDATE: an open result set and a write
	// on the same transaction's connection must not interleave.
	collect := func(query string, args []any, aad func(string) string, tolerant func(string) bool) ([]pending, error) {
		rows, err := tx.Query(query, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []pending
		for rows.Next() {
			var loc, stored string
			if err := rows.Scan(&loc, &stored); err != nil {
				return nil, err
			}
			if stored == "" || IsSealedV2(stored) {
				continue
			}
			out = append(out, pending{location: loc, stored: stored, aad: aad(loc), tolerant: tolerant(loc)})
		}
		return out, rows.Err()
	}

	keys := make([]any, 0, len(sensitiveSettingKeys))
	for k := range sensitiveSettingKeys {
		keys = append(keys, k)
	}
	settingsRows, err := collect(
		`SELECT key, value FROM settings WHERE key IN (?`+strings.Repeat(",?", len(keys)-1)+`)`, keys,
		settingAAD, func(key string) bool { return plaintextTolerantSettingKeys[key] })
	if err != nil {
		return 0, fmt.Errorf("read sensitive settings: %w", err)
	}
	dirRows, err := collect(`SELECT path, git_https_token FROM directories`, nil,
		directoryTokenAAD, func(string) bool { return false })
	if err != nil {
		return 0, fmt.Errorf("read directory tokens: %w", err)
	}

	rewritten := 0
	rewrite := func(p pending, update string, logKey string) error {
		plaintext := p.stored
		if !p.tolerant {
			pt, err := d.encryptor.Decrypt(p.stored, p.aad)
			if err != nil {
				slog.Warn("A stored secret could not be decrypted and was left in its previous format; STORAGE_KEY may have been rotated", logKey, p.location)
				return nil
			}
			plaintext = pt
		}
		sealed, err := d.encryptor.Encrypt(plaintext, p.aad)
		if err != nil {
			return fmt.Errorf("re-encrypt %s %q: encryption failed", logKey, p.location)
		}
		check, err := d.encryptor.Decrypt(sealed, p.aad)
		if err != nil {
			return fmt.Errorf("re-encrypt %s %q: the new value did not decrypt", logKey, p.location)
		}
		if check != plaintext {
			return fmt.Errorf("re-encrypt %s %q: the new value decrypted to something other than the old one", logKey, p.location)
		}
		res, err := tx.Exec(update, sealed, p.location, p.stored)
		if err != nil {
			return fmt.Errorf("re-encrypt %s %q: %w", logKey, p.location, err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("re-encrypt %s %q: %w", logKey, p.location, err)
		} else if n == 1 {
			rewritten++
		}
		return nil
	}
	for _, p := range settingsRows {
		if err := rewrite(p, `UPDATE settings SET value = ? WHERE key = ? AND value = ?`, "setting"); err != nil {
			return 0, err
		}
	}
	for _, p := range dirRows {
		if err := rewrite(p, `UPDATE directories SET git_https_token = ? WHERE path = ? AND git_https_token = ?`, "directory"); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit re-encrypt: %w", err)
	}
	return rewritten, nil
}

// checkNoCaseCollidingUsernames is migration 13's PreCheck. It detects
// usernames that differ only by case -- which the pre-v13 schema's BINARY
// collation allowed to coexist as two distinct accounts -- and fails with
// their exact values rather than let the CREATE UNIQUE INDEX below abort
// with a bare constraint-violation error that names nothing. Case-only
// collisions cannot arise through the application itself: CreateUser
// (database/users.go) has exactly one caller, AuthHandler.Setup, which
// refuses once a single user exists, so this can only fire against a
// database that was altered outside the app (manual SQL, a restored/merged
// backup). That is precisely when an operator needs an explicit stop, not a
// migration that silently renames or drops one of the colliding accounts.
func checkNoCaseCollidingUsernames(tx *sql.Tx) error {
	rows, err := tx.Query(`
		SELECT username FROM users
		WHERE LOWER(username) IN (
			SELECT LOWER(username) FROM users GROUP BY LOWER(username) HAVING COUNT(*) > 1
		)
		ORDER BY LOWER(username), username
	`)
	if err != nil {
		return fmt.Errorf("checking for case-colliding usernames: %w", err)
	}
	defer rows.Close()

	var colliding []string
	for rows.Next() {
		var username string
		if err := rows.Scan(&username); err != nil {
			return fmt.Errorf("scanning colliding username: %w", err)
		}
		colliding = append(colliding, username)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading colliding usernames: %w", err)
	}

	if len(colliding) > 0 {
		return fmt.Errorf(
			"cannot make usernames case-insensitive: %d existing username(s) collide only by case and must be resolved by hand before restarting: %s",
			len(colliding), strings.Join(colliding, ", "),
		)
	}
	return nil
}

func RunMigrations(db *DB) error {
	_, err := db.db.Exec(`
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)
	`)
	if err != nil {
		return fmt.Errorf("failed to create schema_migrations table: %w", err)
	}

	// Forward-version guard (agent-os-99j): detect a database that was
	// migrated by a NEWER binary than this one -- the situation created when
	// an operator rolls back to an older image/tag to recover from a bad
	// release, which the :latest tag and watchtower both actively invite.
	// Rolling back across a migration can corrupt data, so an unrecognized
	// future version must not be applied against silently.
	//
	// MAX(version) over an empty schema_migrations table scans NULL, which
	// Scan below reads as appliedVersion == 0 via sql.NullInt64's zero value.
	// That 0 is indistinguishable from -- and must be treated the same as --
	// a genuinely fresh database that has never been migrated: 0 is never
	// greater than latestKnownVersion, so neither a brand-new database nor a
	// database created before version-stamping existed trips the guard. Both
	// fall through to "assume current, migrate forward from scratch", not
	// "unknown, refuse" -- refusing here would convert a rollback-safety
	// feature into a first-run outage.
	var appliedVersion sql.NullInt64
	if err := db.db.QueryRow("SELECT MAX(version) FROM schema_migrations").Scan(&appliedVersion); err != nil {
		return fmt.Errorf("failed to read schema_migrations max version: %w", err)
	}
	dbVersion := int(appliedVersion.Int64)
	latestKnownVersion := migrations[len(migrations)-1].Version

	// Logged unconditionally, on every startup, not just when the guard
	// trips -- the schema version being invisible in normal operation is
	// half of why this went unnoticed in the first place.
	slog.Info("database schema version", "database_version", dbVersion, "binary_version", latestKnownVersion)

	if dbVersion > latestKnownVersion {
		if os.Getenv(allowSchemaDowngradeEnv) == "1" {
			// Safe, not just permissive: the apply loop below only ever
			// runs a migration when its own version scans sql.ErrNoRows,
			// and every version up to dbVersion is already recorded here
			// by definition. So letting a newer database through does not
			// re-run or re-apply anything against it -- every one of this
			// binary's known migrations is skipped as already-applied,
			// and the loop falls straight through to returning nil.
			slog.Warn(
				"database schema is newer than this binary understands; continuing because "+allowSchemaDowngradeEnv+"=1",
				"database_version", dbVersion, "binary_version", latestKnownVersion,
			)
		} else {
			return fmt.Errorf(
				"FATAL: database schema version %d is newer than this binary understands (%d).\n"+
					"This image is older than the one that last migrated the database.\n"+
					"Rolling back across a migration can corrupt data.\n"+
					"If you know this rollback is safe, set: %s=1",
				dbVersion, latestKnownVersion, allowSchemaDowngradeEnv,
			)
		}
	}

	for _, migration := range migrations {
		var appliedAt string
		err := db.db.QueryRow(
			"SELECT applied_at FROM schema_migrations WHERE version = ?",
			migration.Version,
		).Scan(&appliedAt)

		if err == sql.ErrNoRows {
			tx, err := db.db.Begin()
			if err != nil {
				return fmt.Errorf("failed to begin transaction for migration %d: %w", migration.Version, err)
			}

			if migration.PreCheck != nil {
				if err := migration.PreCheck(tx); err != nil {
					// Rollback error is secondary to the pre-check error
					// already being returned; the tx is abandoned either way.
					_ = tx.Rollback() //nolint:errcheck // The exec error above is already being returned and the tx is abandoned either way; after a successful Commit this is sql.ErrTxDone by design.
					return fmt.Errorf("migration %d pre-check failed: %w", migration.Version, err)
				}
			}

			_, err = tx.Exec(migration.SQL)
			if err != nil {
				_ = tx.Rollback() //nolint:errcheck // The exec error above is already being returned and the tx is abandoned either way; after a successful Commit this is sql.ErrTxDone by design.
				return fmt.Errorf("failed to apply migration %d: %w", migration.Version, err)
			}

			_, err = tx.Exec(
				"INSERT INTO schema_migrations (version, applied_at) VALUES (?, CURRENT_TIMESTAMP)",
				migration.Version,
			)
			if err != nil {
				_ = tx.Rollback() //nolint:errcheck // The exec error above is already being returned and the tx is abandoned either way; after a successful Commit this is sql.ErrTxDone by design.
				return fmt.Errorf("failed to record migration %d: %w", migration.Version, err)
			}

			err = tx.Commit()
			if err != nil {
				return fmt.Errorf("failed to commit migration %d: %w", migration.Version, err)
			}
		} else if err != nil {
			return fmt.Errorf("failed to check migration %d status: %w", migration.Version, err)
		}
	}

	return nil
}

func (d *DB) MigrateStackIDsToRootPrefixed(stacksDir string) error {
	version, err := d.GetSetting("stack_id_version")
	if err != nil {
		return fmt.Errorf("checking stack_id_version: %w", err)
	}
	if version == "2" {
		return nil
	}

	rootPrefix := ""
	if stacksDir != "" {
		idx := strings.LastIndex(stacksDir, "/")
		if idx >= 0 {
			rootPrefix = stacksDir[idx+1:]
		} else {
			rootPrefix = stacksDir
		}
	}
	if rootPrefix == "" {
		rootPrefix = "stacks"
	}

	tx, err := d.db.Begin()
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	// No-op once Commit succeeds (sql.ErrTxDone); the safety net for the
	// early-return error paths below is what matters.
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // The exec error above is already being returned and the tx is abandoned either way; after a successful Commit this is sql.ErrTxDone by design.

	if _, err := tx.Exec("UPDATE directories SET root_dir = ? WHERE root_dir = ''", stacksDir); err != nil {
		return fmt.Errorf("update directory root_dir: %w", err)
	}

	rows, err := tx.Query(`SELECT id, directory FROM stacks`)
	if err != nil {
		return fmt.Errorf("query stacks: %w", err)
	}
	defer rows.Close()

	type idMapping struct {
		oldID string
		newID string
		dir   string
	}
	var mappings []idMapping

	for rows.Next() {
		var id, dir string
		if err := rows.Scan(&id, &dir); err != nil {
			return fmt.Errorf("scan stack: %w", err)
		}

		if strings.Contains(id, "~") {
			continue
		}

		newID := rootPrefix + "~" + id
		mappings = append(mappings, idMapping{oldID: id, newID: newID, dir: dir})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading stacks to migrate: %w", err)
	}
	rows.Close()

	for _, m := range mappings {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO stacks
			(id, directory, compose_file, env_file, project_name, status,
			 is_git_repo, git_branch, git_commit, git_dirty, git_ahead, git_behind)
			SELECT ?, directory, compose_file, env_file, project_name, status,
			 is_git_repo, git_branch, git_commit, git_dirty, git_ahead, git_behind
			FROM stacks WHERE id = ?`, m.newID, m.oldID); err != nil {
			return fmt.Errorf("insert new stack %s: %w", m.newID, err)
		}
		if _, err := tx.Exec(`DELETE FROM stacks WHERE id = ?`, m.oldID); err != nil {
			return fmt.Errorf("delete old stack %s: %w", m.oldID, err)
		}
		if _, err := tx.Exec(`UPDATE action_log SET stack_id = ? WHERE stack_id = ?`, m.newID, m.oldID); err != nil {
			return fmt.Errorf("update action_log %s: %w", m.oldID, err)
		}
		if _, err := tx.Exec(`UPDATE cached_updates SET stack_id = ? WHERE stack_id = ?`, m.newID, m.oldID); err != nil {
			return fmt.Errorf("update cached_updates %s: %w", m.oldID, err)
		}
		if _, err := tx.Exec(`UPDATE update_history SET stack_id = ? WHERE stack_id = ?`, m.newID, m.oldID); err != nil {
			return fmt.Errorf("update update_history %s: %w", m.oldID, err)
		}
	}

	if _, err := tx.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES ('stack_id_version', '2')`); err != nil {
		return fmt.Errorf("update stack_id_version: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	if len(mappings) > 0 {
		fmt.Printf("Migrated %d stack IDs to root-prefixed format (prefix=%s)\n", len(mappings), rootPrefix)
	}

	return nil
}
