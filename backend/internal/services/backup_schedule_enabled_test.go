package services

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// resolveScheduleEnabled decides whether scheduled backups are on
// (agent-os-27xld): the backup_schedule_enabled row, then
// BACKUP_SCHEDULE_ENABLED, then the retired interval scheduler's keys resolved
// exactly as the old code did, each DB over env over default.
//
// The last arm is what keeps an upgrade where migration 27 wrote nothing in
// the state it had. Its two mixed DB/env cases are the ones that decide
// whether that arm resolves the old keys per field, as the old code did, or
// reads only the env: a saved interval of 0 beat an env interval above 0
// (off), and a saved interval of 0 left a BACKUP_SCHEDULE_MODE=scheduled
// install on.
func TestResolveScheduleEnabled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		rows    map[string]string
		envOn   string // BACKUP_SCHEDULE_ENABLED
		envInt  string // BACKUP_SCHEDULE_INTERVAL
		envMode string // BACKUP_SCHEDULE_MODE
		want    bool
	}{
		{name: "nothing set is off", want: false},

		// The switch row wins over everything.
		{name: "row on", rows: map[string]string{"backup_schedule_enabled": "true"}, envOn: "false", want: true},
		{name: "row off beats env on and a legacy interval",
			rows: map[string]string{"backup_schedule_enabled": "false", "backup_schedule_interval": "60"}, envOn: "true", want: false},

		// Then BACKUP_SCHEDULE_ENABLED, over the legacy keys.
		{name: "env on", envOn: "true", want: true},
		{name: "env off beats a legacy env interval", envOn: "false", envInt: "60", want: false},

		// Then the legacy keys, DB over env over default, per field.
		{name: "saved interval 0 beats env interval 60: off",
			rows: map[string]string{"backup_schedule_interval": "0"}, envInt: "60", want: false},
		{name: "saved interval 0 beside env mode scheduled: on",
			rows: map[string]string{"backup_schedule_interval": "0"}, envMode: "scheduled", want: true},
		{name: "saved mode interval beats env mode scheduled: off",
			rows: map[string]string{"backup_schedule_mode": "interval"}, envMode: "scheduled", want: false},
		{name: "saved interval 60: on", rows: map[string]string{"backup_schedule_interval": "60"}, want: true},
		{name: "saved mode scheduled: on", rows: map[string]string{"backup_schedule_mode": "scheduled"}, want: true},
		{name: "env interval 60 alone: on", envInt: "60", want: true},
		{name: "env mode scheduled alone: on", envMode: "scheduled", want: true},
		{name: "unparseable saved interval falls through to env 60: on",
			rows: map[string]string{"backup_schedule_interval": "abc"}, envInt: "60", want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := newTestDB(t)
			for k, v := range tc.rows {
				require.NoError(t, db.SetSetting(k, v))
			}
			cfg := baseCfg(t.TempDir())
			cfg.BackupScheduleEnabled = tc.envOn
			cfg.BackupScheduleInterval = tc.envInt
			cfg.BackupScheduleMode = tc.envMode

			got, err := resolveScheduleEnabled(db, cfg)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)

			bc, err := resolveBackupConfig(db, cfg)
			require.NoError(t, err)
			require.Equal(t, tc.want, bc.ScheduleEnabled, "resolveBackupConfig must carry the same answer")
		})
	}
}
