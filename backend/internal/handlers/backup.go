package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/thinkbig1979/capstan/backend/internal/database"
	"github.com/thinkbig1979/capstan/backend/internal/middleware"
	"github.com/thinkbig1979/capstan/backend/internal/models"
	"github.com/thinkbig1979/capstan/backend/internal/services"

	"github.com/thinkbig1979/capstan/backend/internal/errdefs"
)

// validSnapshotIDRegex matches restic snapshot identifiers: a short or full hex
// ID, or the literal "latest". Used to reject malformed/flag-like values before
// they reach `restic ls` (M5).
var validSnapshotIDRegex = regexp.MustCompile(`^([0-9a-fA-F]{8,64}|latest)$`)

// maxStackIDLen bounds the stackId listSnapshots hands restic as a --tag value.
// It sits far above any ID the scanner builds (a root basename, "~", a
// directory name and a project name, each a single path component) and far
// below Linux's 128 KiB MAX_ARG_STRLEN, past which execve fails with E2BIG and
// the listing answered 500 (OBSERVED with restic 0.18.0, agent-os-qh3g).
const maxStackIDLen = 1024

// BackupHandler serves all /api/settings/backup and /api/backups/* REST
// endpoints. WebSocket streaming routes (/ws/backups/*) are wired separately
// via RegisterWSRoutes (called from main.go).
//
// Durable execution model (Finding #7 / #17):
//
//   - POST /backups/run and POST /backups/restore persist a BackupRun DB row
//     with status="running" and immediately start the operation on a
//     context.Background()-derived goroutine via BackupRunnerRegistry.
//   - The 202 response returns {runId, wsUrl} so existing clients continue to
//     work, but the run PROCEEDS whether or not any WS client ever connects.
//   - The WS endpoints are attach/stream channels: they replay buffered log
//     lines to the client and forward new lines as they arrive.  A WS client
//     disconnect does NOT cancel the run.
//   - GET /backups/runs/:runId returns the durable DB record so clients can
//     poll or reconcile after a disconnect (Finding #17).
type BackupHandler struct {
	svc      *services.BackupService
	db       *database.DB
	logger   *slog.Logger
	registry *services.BackupRunnerRegistry
	// cm is nil until SetConnectionManager is called. wsAttach registered with
	// no ConnectionManager at all before agent-os-teop, which meant a session
	// revocation (logout, password change) never reached these five WS routes —
	// a nil cm here just means "not wired," so a caller that never sets it
	// (every existing test constructing a BackupHandler directly) keeps working
	// unchanged rather than panicking.
	cm *ConnectionManager

	// schedulerMu makes updateSettings' StopScheduler+StartScheduler one
	// transition. StartScheduler reads the stored schedule after the stop, so two
	// saves interleaving as stop, stop, start, start (or one start resolving
	// before the other save wrote) could leave the running scheduler disagreeing
	// with the stored setting (agent-os-z91e.30). Taken after the settings are
	// written, so each pair resolves against its own write or a later one.
	schedulerMu sync.Mutex
}

// NewBackupHandler creates a BackupHandler. Call RegisterRoutes and
// RegisterWSRoutes from main.go after construction.
func NewBackupHandler(
	svc *services.BackupService,
	db *database.DB,
	logger *slog.Logger,
) *BackupHandler {
	return &BackupHandler{
		svc:      svc,
		db:       db,
		logger:   logger,
		registry: services.NewBackupRunnerRegistry(db, svc, logger),
	}
}

// SetConnectionManager wires the shared ConnectionManager the five
// /ws/backups/* routes register their live connections with, so a session
// revocation (logout, password change) can close them like every other WS
// route. Not required for the handler to function — wsAttach degrades to
// "not tracked, not capped" when this is never called (agent-os-teop).
func (h *BackupHandler) SetConnectionManager(cm *ConnectionManager) {
	h.cm = cm
}

// Stop stops the handler's durable-run registry: its GC loop and, critically,
// blocks — with no bound — until every in-flight exec goroutine (backup/
// restore/sync/dr-restore/prune) has fully finished, including its terminal
// DB write. Callers that own a BackupHandler's lifecycle via t.Cleanup must
// call this before releasing anything those goroutines still write to (the
// DB handle, a t.TempDir()), since they run detached on context.Background()
// and nothing else joins them. See agent-os-80n.
//
// main.go's graceful shutdown uses StopWithTimeout instead — see its doc
// comment for why an unbounded wait is not appropriate there.
func (h *BackupHandler) Stop() {
	h.registry.Stop()
}

// StopWithTimeout is Stop, bounded: it returns true if every in-flight exec
// goroutine finished within timeout, false if the bound expired first. See
// BackupRunnerRegistry.StopWithTimeout for what happens on expiry (nothing is
// stranded — the startup sweeper reconciles any row still "running"). This is
// the method main.go's graceful shutdown calls, after srv.Shutdown has
// stopped the HTTP server from accepting the requests that start new runs.
// See agent-os-7a5.
func (h *BackupHandler) StopWithTimeout(timeout time.Duration) bool {
	return h.registry.StopWithTimeout(timeout)
}

// VerifyLauncher is the registry the backup scheduler's weekly repository
// check launches through, so a scheduled check gets the same run row, stream
// and shutdown drain as a manual one (agent-os-ffaj). main.go passes it to
// BackupSchedulerService.SetVerifier.
func (h *BackupHandler) VerifyLauncher() services.VerifyLauncher {
	return h.registry
}

// RegisterRoutes registers all backup REST routes under the authenticated
// protected group.
func (h *BackupHandler) RegisterRoutes(group *gin.RouterGroup) {
	// Settings
	group.GET("/settings/backup", h.getSettings)
	group.PUT("/settings/backup", h.updateSettings)

	// Policies
	group.GET("/backups/policies", h.listPolicies)
	group.PUT("/backups/policies/stack/:stackId", h.upsertPolicy)
	group.DELETE("/backups/policies/stack/:stackId", h.deletePolicy)

	// Status & history
	group.GET("/backups/status", h.getStatus)
	group.GET("/backups/history", h.getHistory)

	// Run detail — the durable source of truth for Finding #17.
	// Returns the BackupRun record + run items for the given runId.
	group.GET("/backups/runs/:runId", h.getRunDetail)

	// Snapshots
	group.GET("/backups/snapshots", h.listSnapshots)
	group.GET("/backups/snapshots/:snapshotId/preview", h.previewSnapshot)

	// Operations — kick off durable runs; WS streaming wired in RegisterWSRoutes.
	group.POST("/backups/run", h.runBackup)
	group.GET("/backups/sync/preflight", h.syncPreflight)
	group.POST("/backups/sync", h.runSync)
	group.POST("/backups/restore", h.runRestore)
	group.POST("/backups/dr-restore", h.runDRRestore)
	group.POST("/backups/prune", h.runPrune)
	group.POST("/backups/verify", h.runVerify)

	// Repo / cloud utility
	group.POST("/backups/repo/init", h.repoInit)
	group.POST("/backups/cloud/test", h.cloudTest)
}

// ───────────────────────────────────────────
// Settings
// ───────────────────────────────────────────

func (h *BackupHandler) getSettings(c *gin.Context) {
	db := h.db
	cfg := h.svc.Config()

	// agent-os-l42o: both of these now separate "no such setting" from "this
	// database could not answer". Reporting the defaults as the effective
	// configuration on a fault would tell the operator their remote repository
	// is a local path they never chose.
	bc, err := services.ResolveBackupConfigWithCfg(db, cfg)
	if err != nil {
		h.internalError(c, "Failed to read backup settings", err)
		return
	}
	repoSrc, pwSrc, hasPassword, err := services.RepoSettingSources(db, cfg)
	if err != nil {
		h.internalError(c, "Failed to read backup settings", err)
		return
	}

	// A restic repository URI legitimately embeds credentials
	// (rest:https://user:pass@host/, s3:https://KEY:SECRET@host/bucket), and
	// this response is served to every authenticated client. hasPassword and
	// passwordSource below mask the password FIELD; without this the field that
	// can carry the same password went out in clear (agent-os-57xj).
	repository := services.RedactURLUserinfo(bc.ResticRepository)

	// Whether that redaction actually removed something. The UI seeds an
	// ordinary editable input from `repository` above, so without this flag a
	// value with a credential hidden inside it and one with nothing hidden look
	// identical to the operator — they only learn the difference from the 422
	// the guard below returns AFTER they have edited the path, by which point
	// they need a credential they may not have.
	//
	// Derived by comparison rather than by re-parsing: a difference between the
	// redacted value and the raw one means RedactURLUserinfo spliced a marker in.
	// That keeps the flag in step with the redactor by construction — a second
	// detector would be a second implementation free to drift from the first,
	// silently and in a security-relevant direction.
	//
	// It carries one bit and never the raw value.
	//
	// WHERE THIS IS EXACT, AND WHERE IT IS NOT. Both stated because a refactor of
	// redact_url.go is what would move them, and because the flag is only ever as
	// good as the redactor it is reading:
	//
	//   1. Exact wherever the redactor returns `raw` rather than u.String():
	//      the no-userinfo and empty-userinfo guards in RedactURLUserinfo, and
	//      spliceUserinfo. Returning u.String() in any of those would
	//      re-serialise a credential-free URL — case-folding a scheme,
	//      re-encoding a path — making redacted != raw with no credential
	//      present, and this flag would then warn about a field that hides
	//      nothing. Pinned by the empty-userinfo, sftp and empty-user-AND-
	//      password arms of TestGetSettings_FlagsARedactedRepositoryCredential.
	//
	//      agent-os-zzhs fixed two ways this was previously inexact, both
	//      OBSERVED at the time and both now pinned by tests rather than
	//      described here: "rest:http://:@host:8000/repo/" was marked despite
	//      carrying nothing (Go reports that password as empty but SET, so the
	//      old u.User.String() == "" guard missed it), and a credential
	//      containing "/" survived untouched while this flag read FALSE.
	//
	//   2. Was NOT exact in one direction, and it was the direction that
	//      mattered: the flag read FALSE for a repository shape the redactor
	//      could not reach at all — an opaque form embedding a password with
	//      no "//" ("sftp:user:SECRET@host:/path", "s3:KEY:SECRET@host/bucket",
	//      and the rclone connection string "rclone::sftp,...,pass=OBSCURED:path")
	//      was served in clear and unflagged. agent-os-qonw closed it at two
	//      layers: none of those is a form the backend reads a credential
	//      from, so updateSettings below now refuses them at save via
	//      services.ValidateRepositoryForm, and for rows stored before that
	//      the redactor stars them, which flips this flag to TRUE by
	//      derivation. ("rclone:user:SECRET@remote:path" is NOT among them:
	//      rclone's remote:path grammar has no credential position, so it is
	//      a path and is left alone.) The discrimination from
	//      "sftp:user@host:/path", "b2:bucket:path", "rclone:remote:path",
	//      "rclone:gdrive:edwin@example.com" and paths holding an image digest
	//      ("sftp:user@host:/backups/nginx@sha256:abc") — which carry no
	//      secret, and over-starring any of which would reproduce the zzhs
	//      lockout — is pinned in redact_url_test.go and in this handler's
	//      tests. The validator and the redactor read ONE grammar table, so
	//      "refused at save" and "starred on read" cannot drift apart.
	//
	//   3. Also not exact the other way on the parse-error fallback: it splices
	//      the marker wherever it finds a userinfo boundary with a non-empty
	//      component, without judging whether that component is secret. An
	//      unparseable "ssh://git@host/..." is flagged though "git" is not a
	//      secret — the same deliberate choice RedactURLUserinfo documents for
	//      the parse-success path, since the alternative is an allowlist of
	//      usernames judged safe.
	//
	//   The fix for any of these belongs in redact_url.go, never here: moving it
	//   here would build the second detector this comparison exists to avoid.
	hasEmbeddedCredential := repository != bc.ResticRepository

	// The rclone remote can be a connection string carrying keys
	// (":s3,access_key_id=...,secret_access_key=..."), which is why
	// rclone_remote is a sensitive setting; it is served masked, with the
	// same has-credential flag as the repository (agent-os-qnso).
	rcloneRemote := services.RedactRcloneRemote(bc.RcloneRemote)
	rcloneRemoteHasCredential := rcloneRemote != bc.RcloneRemote

	// Every field below comes from bc, the config the engine itself acts on
	// (agent-os-p7hf). The form used to read the rows itself with hardcoded
	// defaults, skipping the BACKUP_KEEP_* and other env fallbacks: with
	// BACKUP_KEEP_DAILY=30 and no saved row it showed 7, and an operator who
	// raised that "7" to 10 cut retention from 30 to 10 for the next
	// `forget --prune`. A second resolution here is a second source of truth.
	//
	// Fail-closed as before (agent-os-1gqn): bc and RepoSettingSources above,
	// and VerifyWeeklyEnabled here, all return an error on an unreadable
	// setting, so a fault is a 500, never a page of defaults the next Save
	// would write over the real configuration.
	verifyWeekly, err := services.VerifyWeeklyEnabled(db)
	if err != nil {
		h.internalError(c, "Failed to read the weekly verify setting", err)
		return
	}

	// scheduleDays is always an array, never null: the UI iterates it directly
	// and a JSON null would break that. An unparseable stored value degrades to
	// the empty array rather than failing the whole settings read.
	//
	// LEGITIMATE for the getter-errors ratchet, and not on the strength of that
	// degradation alone: the WRITE path is what makes the error unreachable. The
	// only route a value takes into backup_schedule_days is
	// validateScheduleTimeDays, which runs this same ParseWeekdays and returns its
	// error to the caller, so anything stored has already parsed once. An error
	// here would therefore mean the column was changed underneath the
	// application rather than that a user sent something bad -- and even then
	// nothing is lost, because the scheduler re-reads and re-validates the
	// column itself (services.ParseDailySchedule, called from the backup
	// service's schedule lookups) instead of trusting this read-back, which
	// exists only to render the settings form.
	scheduleDays := scheduleDaysForForm(bc.ScheduleDays)
	tzName, tzOffset := services.ServerTimezone()

	av := h.svc.Available()
	repoStatus := h.svc.CheckRepository(c.Request.Context())

	c.JSON(http.StatusOK, gin.H{
		"repository":            repository,
		"hasEmbeddedCredential": hasEmbeddedCredential,
		"repositorySource":      repoSrc,
		"hasPassword":           hasPassword,
		"passwordSource":        pwSrc,
		// One bit, never the password: the effective password has spaces at
		// an end that restic ignores (agent-os-v8ig).
		"passwordEdgeWhitespace":    services.ResticPasswordHasEdgeSpaces(bc.ResticPassword),
		"keepDaily":                 bc.KeepDaily,
		"keepWeekly":                bc.KeepWeekly,
		"keepMonthly":               bc.KeepMonthly,
		"keepYearly":                bc.KeepYearly,
		"autoPrune":                 bc.AutoPrune,
		"scheduleEnabled":           bc.ScheduleEnabled,
		"scheduleTime":              bc.ScheduleTime,
		"scheduleDays":              scheduleDays,
		"serverTimezone":            tzName,
		"serverTimeOffset":          tzOffset,
		"syncAfterBackup":           bc.SyncAfter,
		"verifyWeekly":              verifyWeekly,
		"rcloneRemote":              rcloneRemote,
		"rcloneRemoteHasCredential": rcloneRemoteHasCredential,
		"rclonePath":                bc.RclonePath,
		"rcloneTransfers":           bc.RcloneTransfers,
		"hostname":                  bc.BackupHostname,
		"resticAvailable":           av.ResticPresent,
		"rcloneAvailable":           av.RclonePresent,
		"repoState":                 repoStatus.RepoState,
		"repoStateMessage":          repoStatus.Message,
	})
}

// backupSettingsRequest defines the writable fields for PUT /api/settings/backup.
// All pointer fields are optional; nil means "leave unchanged".
// An empty string value clears the DB override (reverts to env fallback).
type backupSettingsRequest struct {
	Repository      *string `json:"repository"`
	Password        *string `json:"password"`
	KeepDaily       *int    `json:"keepDaily"`
	KeepWeekly      *int    `json:"keepWeekly"`
	KeepMonthly     *int    `json:"keepMonthly"`
	KeepYearly      *int    `json:"keepYearly"`
	AutoPrune       *bool   `json:"autoPrune"`
	ScheduleEnabled *bool   `json:"scheduleEnabled"`
	ScheduleTime    *string `json:"scheduleTime"`
	ScheduleDays    *[]int  `json:"scheduleDays"`
	SyncAfterBackup *bool   `json:"syncAfterBackup"`
	VerifyWeekly    *bool   `json:"verifyWeekly"`
	RcloneRemote    *string `json:"rcloneRemote"`
	RclonePath      *string `json:"rclonePath"`
	RcloneTransfers *int    `json:"rcloneTransfers"`
	Hostname        *string `json:"hostname"`

	// The retired interval scheduler's fields (agent-os-27xld). Decoded only
	// so a request that still sends them is refused with 400 rather than
	// silently ignored: a script setting an interval of 60 would otherwise get
	// a 200 and no scheduled backups. See refuseRetiredScheduleFields.
	ScheduleIntervalMinutes *json.RawMessage `json:"scheduleIntervalMinutes"`
	ScheduleMode            *json.RawMessage `json:"scheduleMode"`
}

// retiredScheduleFieldsMessage is the 400 a request carrying a retired field
// gets.
const retiredScheduleFieldsMessage = "scheduleIntervalMinutes and scheduleMode were removed: scheduled backups run at scheduleTime on scheduleDays, switched on and off with scheduleEnabled"

// sendsRetiredScheduleFields reports whether r sets a field of the retired
// interval scheduler.
func (r *backupSettingsRequest) sendsRetiredScheduleFields() bool {
	return r.ScheduleIntervalMinutes != nil || r.ScheduleMode != nil
}

// backupFieldsAllowedLocked are the backupSettingsRequest fields a locked
// session may set: none of them changes where backups go, with what
// credential, or how long they are kept.
var backupFieldsAllowedLocked = []string{
	"scheduleEnabled", "scheduleTime", "scheduleDays",
	"syncAfterBackup", "verifyWeekly", "rcloneTransfers", "hostname",
}

// changesDestinationOrRetention reports whether the request sets a field
// outside backupFieldsAllowedLocked: the repository, its password, the
// rclone remote and path, the retention, and any field added later, which a
// locked session may not change (agent-os-h71i, 97pn).
func (r *backupSettingsRequest) changesDestinationOrRetention() bool {
	return setsFieldOutside(r, backupFieldsAllowedLocked...)
}

// backupRetentionFields are the fields that only change how long backups are
// kept. A locked request that sets them and nothing else outside
// backupFieldsAllowedLocked is refused with the retention's own reason
// (agent-os-wxap).
var backupRetentionFields = []string{"keepDaily", "keepWeekly", "keepMonthly", "keepYearly", "autoPrune"}

// lockedRefusal is the action and reason a locked refusal of r gives: the
// retention's when r changes only the retention, the repository's otherwise
// (a destination, a credential, or a field added later).
func (r *backupSettingsRequest) lockedRefusal() (action, reason string) {
	if setsFieldOutside(r, append(slices.Clone(backupFieldsAllowedLocked), backupRetentionFields...)...) {
		return "change where backups go, their credentials or their retention", lockedBackupSettingsReason
	}
	return "change how long backups are kept", lockedBackupRetentionReason
}

// scheduleDaysForForm renders a stored weekday list as the JSON array the
// settings forms iterate: always an array, never null, and empty when the
// stored value does not parse. The comment at its call in getSettings says why
// that degradation is safe; it holds for the cleanup policy too, whose only
// write path is the same validateScheduleTimeDays.
func scheduleDaysForForm(csv string) []int {
	days := []int{}
	if parsed, err := services.ParseWeekdays(csv); err == nil { //geterrors:ignore this read-back exists only to render the settings form; the authoritative parse is the scheduler's own (services.ParseDailySchedule), which logs and falls back
		for _, day := range parsed {
			days = append(days, int(day))
		}
	}
	return days
}

// validateScheduleTimeDays validates a schedule's time and days where present
// and returns the days in their stored comma-separated form. Absent (nil)
// fields are not validated: nil means "leave unchanged". Backup settings and
// the Docker cleanup policy both call it (agent-os-27xld).
//
// Validation goes through the services helpers so the handlers and the
// schedulers can never disagree about what is acceptable. Their errors are
// plain values with operator-readable messages; any non-nil error is a 400.
func validateScheduleTimeDays(timeOfDay *string, days *[]int) (daysCSV string, err error) {
	if timeOfDay != nil {
		if _, _, err := services.ParseScheduleTime(*timeOfDay); err != nil {
			return "", err
		}
	}

	if days != nil {
		parts := make([]string, 0, len(*days))
		for _, day := range *days {
			parts = append(parts, strconv.Itoa(day))
		}
		// ParseWeekdays owns the range check, the empty-list rejection and the
		// sort/dedupe; FormatWeekdays renders the normalised result back.
		weekdays, err := services.ParseWeekdays(strings.Join(parts, ","))
		if err != nil {
			return "", err
		}
		daysCSV = services.FormatWeekdays(weekdays)
	}

	return daysCSV, nil
}

func (h *BackupHandler) updateSettings(c *gin.Context) {
	var req backupSettingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"Invalid request body",
		))
		return
	}
	if req.sendsRetiredScheduleFields() {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			retiredScheduleFieldsMessage,
		))
		return
	}

	// Where and with what credential backups go, and how long they are kept,
	// need the password (agent-os-h71i): a locked session that could point
	// the repository at a place it controls reads every stack's .env from
	// the next snapshot, and keep=1 with autoPrune would let the next run
	// destroy the backups. A schedule or hostname edit stays allowed.
	action, reason := req.lockedRefusal()
	if req.changesDestinationOrRetention() && refuseLocked(c, action, reason) {
		return
	}

	// scheduleChanged covers EVERY field the scheduler reads: changing only the
	// switch, time or days would otherwise leave the running scheduler on its
	// old configuration until the next process restart.
	scheduleChanged := false

	// Validate all schedule fields before writing any of them, so a bad value
	// cannot leave a half-applied schedule behind.
	scheduleDaysCSV, err := validateScheduleTimeDays(req.ScheduleTime, req.ScheduleDays)
	if err != nil {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			err.Error(),
		))
		return
	}

	// The remote is the first rclone positional ("<remote>:<path>"). rclone
	// never names a remote with a leading '-', and one that does is parsed as
	// a flag: OBSERVED with v1.60.1, "--log-file=/p" made rclone create "/p:"
	// (agent-os-tyl6). The argv builders also put "--" before positionals,
	// which covers values stored before this check existed.
	// The form is seeded from the masked GET value, so posting it back
	// unedited would replace the stored keys with "***" (agent-os-qnso), as
	// for the repository above. RedactRcloneRemote leaves two markers: "=***"
	// for a parameter value and "***@" for URL userinfo in the remote name
	// (review S6). Both are refused by pattern, the repository's rule.
	if req.RcloneRemote != nil && (strings.Contains(*req.RcloneRemote, services.RcloneRedactionMarker) ||
		strings.Contains(*req.RcloneRemote, services.UserinfoRedactionMarker)) {
		handleError(c, models.NewAppError(
			http.StatusUnprocessableEntity,
			models.ErrValidation,
			"The rclone remote still contains masked values (=***). Re-enter the full remote including its keys, or leave the field unchanged.",
		))
		return
	}
	if req.RcloneRemote != nil && strings.HasPrefix(*req.RcloneRemote, "-") {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"rclone remote must not start with '-'",
		))
		return
	}

	var values []database.SettingValue
	if req.Repository != nil {
		// Refuse to persist a value still carrying the redaction marker.
		//
		// GET /backup/settings now redacts an embedded credential
		// (agent-os-57xj), and the UI seeds its editable Repository input from
		// that response. So an operator who edits any OTHER part of the
		// field — fixing a typo in the path — would otherwise POST back
		// "rest:https://***@host/repo/" and DESTROY the stored credential,
		// with no warning and no way to see what was lost.
		//
		// A clear 422 rather than silently ignoring the field: ignoring it
		// would also discard the path edit they did intend, and tell them
		// nothing. The adjacent password field solves the same problem with
		// "leave blank to keep current"; this is that affordance for a field
		// that cannot be blank.
		if strings.Contains(*req.Repository, services.UserinfoRedactionMarker) {
			handleError(c, models.NewAppError(
				http.StatusUnprocessableEntity,
				models.ErrValidation,
				"The repository value still contains the redacted credential marker (***). Re-enter the full repository URI including its credentials, or leave the field unchanged.",
			))
			return
		}
		// Refuse an inline credential the backend would never read
		// (agent-os-qonw): "sftp:user:PW@host:/path" is a misconfiguration
		// restic reads as host "user", and storing it only to star it out on
		// read would make a backup that cannot work look handled. The
		// grammar lives with the redactor so the two agree on every shape.
		if err := services.ValidateRepositoryForm(*req.Repository); err != nil {
			handleError(c, models.NewAppError(
				http.StatusUnprocessableEntity,
				models.ErrValidation,
				err.Error(),
			))
			return
		}
		values = append(values, database.SettingValue{Key: "restic_repository", Value: *req.Repository})
	}
	if req.Password != nil && *req.Password != "" {
		values = append(values, database.SettingValue{Key: "restic_password", Value: *req.Password})
	}
	if req.KeepDaily != nil {
		values = append(values, database.SettingValue{Key: "backup_keep_daily", Value: strconv.Itoa(*req.KeepDaily)})
	}
	if req.KeepWeekly != nil {
		values = append(values, database.SettingValue{Key: "backup_keep_weekly", Value: strconv.Itoa(*req.KeepWeekly)})
	}
	if req.KeepMonthly != nil {
		values = append(values, database.SettingValue{Key: "backup_keep_monthly", Value: strconv.Itoa(*req.KeepMonthly)})
	}
	if req.KeepYearly != nil {
		values = append(values, database.SettingValue{Key: "backup_keep_yearly", Value: strconv.Itoa(*req.KeepYearly)})
	}
	if req.AutoPrune != nil {
		values = append(values, database.SettingValue{Key: "backup_auto_prune", Value: strconv.FormatBool(*req.AutoPrune)})
	}
	if req.ScheduleEnabled != nil {
		scheduleChanged = true
		values = append(values, database.SettingValue{Key: "backup_schedule_enabled", Value: strconv.FormatBool(*req.ScheduleEnabled)})
	}
	if req.ScheduleTime != nil {
		scheduleChanged = true
		values = append(values, database.SettingValue{Key: "backup_schedule_time", Value: *req.ScheduleTime})
	}
	if req.ScheduleDays != nil {
		scheduleChanged = true
		values = append(values, database.SettingValue{Key: "backup_schedule_days", Value: scheduleDaysCSV})
	}
	if req.SyncAfterBackup != nil {
		values = append(values, database.SettingValue{Key: "backup_sync_after", Value: strconv.FormatBool(*req.SyncAfterBackup)})
	}
	// Not a schedule change: the scheduler reads it at the end of each cycle,
	// so no restart is needed for it to take effect.
	if req.VerifyWeekly != nil {
		values = append(values, database.SettingValue{Key: services.SettingBackupVerifyWeekly, Value: strconv.FormatBool(*req.VerifyWeekly)})
	}
	if req.RcloneRemote != nil {
		values = append(values, database.SettingValue{Key: "rclone_remote", Value: *req.RcloneRemote})
	}
	if req.RclonePath != nil {
		values = append(values, database.SettingValue{Key: "rclone_path", Value: *req.RclonePath})
	}
	if req.RcloneTransfers != nil {
		values = append(values, database.SettingValue{Key: "rclone_transfers", Value: strconv.Itoa(*req.RcloneTransfers)})
	}
	if req.Hostname != nil {
		values = append(values, database.SettingValue{Key: "backup_hostname", Value: *req.Hostname})
	}

	// One transaction: a storage fault part-way leaves every setting as it
	// was, not the form half-applied (agent-os-u0nd).
	if err := h.db.SetSettings(values); err != nil {
		if respondIfEncryptionUnavailable(c, err) {
			return
		}
		h.internalError(c, "Failed to save backup settings", err)
		return
	}

	if scheduleChanged {
		h.schedulerMu.Lock()
		h.svc.StopScheduler()
		// Unconditionally re-ask the service to start. StartScheduler resolves
		// the switch itself and declines when scheduled backups are off.
		h.svc.StartScheduler()
		h.schedulerMu.Unlock()
	}

	h.getSettings(c)
}

// ───────────────────────────────────────────
// Policies
// ───────────────────────────────────────────

func (h *BackupHandler) listPolicies(c *gin.Context) {
	policies, err := h.db.GetBackupPolicies()
	if err != nil {
		h.internalError(c, "Failed to list backup policies", err)
		return
	}
	if policies == nil {
		policies = []models.BackupPolicy{}
	}
	c.JSON(http.StatusOK, gin.H{"policies": policies})
}

type upsertPolicyRequest struct {
	Enabled    bool   `json:"enabled"`
	StopPolicy string `json:"stopPolicy"`
}

func (h *BackupHandler) upsertPolicy(c *gin.Context) {
	// A policy decides which stacks are backed up and how (agent-os-tp3g).
	if refuseLocked(c, "change which stacks are backed up", lockedBackupPolicyReason) {
		return
	}
	stackID := c.Param("stackId")

	if _, err := h.db.GetStack(stackID); err != nil {
		// agent-os-7lg1: a fault here must not become a silent 404. That split
		// is made once now, in handleDBError (respond.go), on the typed
		// errdefs.ErrNotFound that only internal/database can mint
		// (agent-os-ymyc). Wire shape unchanged: 404 STACK_NOT_FOUND
		// "Stack not found" for an absent stack, 500 with this message for a
		// fault.
		handleDBError(c, err, "Failed to load stack")
		return
	}

	var req upsertPolicyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"Invalid request body",
		))
		return
	}

	stopPolicy := req.StopPolicy
	if stopPolicy == "" {
		stopPolicy = "stop"
	}
	// Validate against the DB CHECK constraint (stop_policy IN ('stop','hot')).
	if stopPolicy != "stop" && stopPolicy != "hot" {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"stopPolicy must be 'stop' or 'hot'",
		))
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	// agent-os-1gqn, the same defect as updates.go's auto-update policy upsert:
	// a discarded error read as "no policy yet", so UpsertBackupPolicy below
	// replaced the operator's stored row with a fresh generateID() and a
	// CreatedAt of now. An absent row is the ordinary first-save case and still
	// takes that path.
	existing, err := h.db.GetBackupPolicy(stackID)
	if err != nil && !errors.Is(err, errdefs.ErrNotFound) {
		h.internalError(c, "Failed to read the existing backup policy", err)
		return
	}

	policy := &models.BackupPolicy{
		ID:         generateID(),
		TargetType: "stack",
		TargetID:   stackID,
		Enabled:    req.Enabled,
		StopPolicy: stopPolicy,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if existing != nil {
		policy.ID = existing.ID
		policy.CreatedAt = existing.CreatedAt
	}

	if err := h.db.UpsertBackupPolicy(policy); err != nil {
		h.internalError(c, "Failed to save backup policy", err)
		return
	}

	BroadcastEvent(models.StackEvent{Type: "backup_policy_changed", Timestamp: time.Now()})
	c.JSON(http.StatusOK, policy)
}

func (h *BackupHandler) deletePolicy(c *gin.Context) {
	// A policy decides which stacks are backed up and how (agent-os-tp3g).
	if refuseLocked(c, "change which stacks are backed up", lockedBackupPolicyReason) {
		return
	}
	stackID := c.Param("stackId")

	if err := h.db.DeleteBackupPolicy(stackID); err != nil {
		h.internalError(c, "Failed to delete backup policy", err)
		return
	}

	BroadcastEvent(models.StackEvent{Type: "backup_policy_changed", Timestamp: time.Now()})
	c.Status(http.StatusNoContent)
}

// ───────────────────────────────────────────
// Status & history
// ───────────────────────────────────────────

func (h *BackupHandler) getStatus(c *gin.Context) {
	av := h.svc.Available()
	repoStatus := h.svc.CheckRepository(c.Request.Context())

	policies, err := h.db.GetEnabledBackupPolicies()
	if err != nil {
		h.internalError(c, "Failed to get enabled policies", err)
		return
	}

	// Refused rather than defaulted: GetEnabledBackupPolicies above already
	// answers this same database with 500, so reporting lastRun:null from a
	// database that could not be read would be an oversight rather than a
	// choice (agent-os-1gqn). No errdefs.ErrNotFound arm, and none is possible:
	// GetBackupRuns is a multi-row query (database/backup.go:98-104) that
	// returns an empty slice with a nil error when there are no runs, so every
	// error it can return is a fault.
	runs, err := h.db.GetBackupRuns(1)
	if err != nil {
		h.internalError(c, "Failed to read the most recent backup run", err)
		return
	}
	var lastRun *models.BackupRun
	if len(runs) > 0 {
		lastRun = &runs[0]
	}

	var repoSizeBytes *int64
	if repoStatus.RepoReachable {
		repoSizeBytes = h.svc.RepoSizeBytes(c.Request.Context())
	}

	// lastVerify is the WARNING CHANNEL for repository integrity
	// (agent-os-j1jw). A failed verification does not block backups -- see
	// services.VerifyRepositoryData for why -- so this is where an operator
	// learns that the repository could not be read. It is reported separately
	// from lastRun because lastRun is the newest run of ANY kind, and a
	// verify failure would be hidden by the next backup that succeeds.
	//
	// Refused rather than defaulted, for the same reason lastRun above is:
	// reporting "no verification on record" from a database that could not be
	// read would understate a failure as an absence.
	verifyRuns, _, err := h.db.GetBackupRunsFiltered(models.BackupHistoryFilters{
		Kind:  string(services.RunKindVerify),
		Page:  1,
		Limit: 1,
	})
	if err != nil {
		h.internalError(c, "Failed to read the most recent verify run", err)
		return
	}
	var lastVerify *models.BackupRun
	if len(verifyRuns) > 0 {
		lastVerify = &verifyRuns[0]
	}

	c.JSON(http.StatusOK, gin.H{
		"resticAvailable":   av.ResticPresent,
		"rcloneAvailable":   av.RclonePresent,
		"repoState":         repoStatus.RepoState,
		"repoStateMessage":  repoStatus.Message,
		"enabledStackCount": len(policies),
		"lastRun":           lastRun,
		"lastVerify":        lastVerify,
		"nextRunAt":         h.svc.NextRunAt(),
		"repoSizeBytes":     repoSizeBytes,
		"schedulerRunning":  h.svc.SchedulerRunning(),
	})
}

const (
	// defaultBackupHistoryLimit preserves the page size this endpoint served
	// before it was paginated, so an existing caller that sends no limit sees
	// the same number of runs it always did.
	defaultBackupHistoryLimit = 50

	// maxBackupHistoryLimit caps how many runs one request can pull, so a
	// client asking for limit=100000 cannot make the server materialise the
	// whole table. Note this has no counterpart in getUpdateHistory, which
	// guards only that limit is positive — the cap is added here rather than
	// mirrored from there.
	maxBackupHistoryLimit = 100
)

// getHistory serves GET /backups/history: one page of backup runs, newest
// first, plus the total matching the filters.
//
// Query parameters mirror getUpdateHistory in updates.go — page, limit, status,
// trigger, from, to — with kind in place of the update log's container/stack
// dimensions, and an unparseable page/limit/date falling back to the default
// rather than erroring, exactly as the update log does.
//
// The "runs" key keeps its name and meaning; the pagination fields are added
// alongside it, so a client that only reads "runs" is unaffected.
func (h *BackupHandler) getHistory(c *gin.Context) {
	filters := models.BackupHistoryFilters{
		Page:    1,
		Limit:   defaultBackupHistoryLimit,
		Status:  c.Query("status"),
		Kind:    c.Query("kind"),
		Trigger: c.Query("trigger"),
	}

	// The four parses below -- page, limit, from, to -- are LEGITIMATE for the
	// getter-errors ratchet, and they are the reason this file's SOFT count
	// moved. Every one reads a URL QUERY PARAMETER, so the error means "the
	// client sent something that is not a number / not an RFC3339 timestamp",
	// never that a database or the Docker daemon could not be reached. There is
	// no fault to surface and nothing to log: the value is attacker-controlled
	// and arrives wrong as a matter of course. Ignoring it leaves the documented
	// default in place, which is this endpoint's stated contract (see the
	// docblock above) and matches the update log it was modelled on.
	//
	// The genuine faults in this handler are NOT softened: GetBackupRunsFiltered
	// below returns its error to internalError.
	if p := c.Query("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { //geterrors:ignore client-supplied ?page: malformed and absent both take the default, and the genuine faults in this handler are returned (see the comment above)
			filters.Page = v
		}
	}
	if l := c.Query("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { //geterrors:ignore client-supplied ?limit: malformed and absent both take the default, which is then clamped below
			filters.Limit = v
		}
	}
	if filters.Limit > maxBackupHistoryLimit {
		filters.Limit = maxBackupHistoryLimit
	}
	if from := c.Query("from"); from != "" {
		if t, err := time.Parse(time.RFC3339, from); err == nil { //geterrors:ignore client-supplied ?from: an unparseable timestamp leaves the filter unset, the same as omitting the parameter
			filters.From = &t
		}
	}
	if to := c.Query("to"); to != "" {
		if t, err := time.Parse(time.RFC3339, to); err == nil { //geterrors:ignore client-supplied ?to: as for ?from above
			filters.To = &t
		}
	}

	runs, total, err := h.db.GetBackupRunsFiltered(filters)
	if err != nil {
		h.internalError(c, "Failed to get backup history", err)
		return
	}
	if runs == nil {
		runs = []models.BackupRun{}
	}

	totalPages := total / filters.Limit
	if total%filters.Limit > 0 {
		totalPages++
	}

	c.JSON(http.StatusOK, gin.H{
		"runs":       runs,
		"total":      total,
		"page":       filters.Page,
		"limit":      filters.Limit,
		"totalPages": totalPages,
	})
}

// getRunDetail returns the durable record for a specific run ID, including
// per-stack items. This is the Finding #17 status endpoint: a client that
// disconnected from the WS stream can call this to reconcile to server truth.
//
// Response shape:
//
//	{"run": BackupRun, "items": []BackupRunItem}
func (h *BackupHandler) getRunDetail(c *gin.Context) {
	runID := c.Param("runId")

	run, err := h.db.GetBackupRunByID(runID)
	if err != nil {
		// agent-os-3h9x (the generalised agent-os-7lg1 class): GetBackupRunByID
		// used to return the bare Scan error, so ANY failure — a closed
		// connection, a corrupt file — arrived here looking exactly like an
		// absent run and became a silent 404. That is fixed at its source now:
		// GetBackupRunByID() in internal/database/backup.go returns
		// errdefs.ErrNotFound for an absent row and the fault unchanged, and
		// handleDBError makes the split once (agent-os-ymyc).
		handleDBError(c, err, "Failed to load backup run")
		return
	}

	items, err := h.db.GetBackupRunItems(runID)
	if err != nil {
		h.internalError(c, "Failed to fetch backup run items", err)
		return
	}
	if items == nil {
		items = []models.BackupRunItem{}
	}

	c.JSON(http.StatusOK, gin.H{
		"run":   run,
		"items": items,
	})
}

// ───────────────────────────────────────────
// Snapshots
// ───────────────────────────────────────────

// repoCouldNotBeRead reports whether the repository state means "configured,
// but this request could not read it" — as opposed to "no repository exists",
// which is an ordinary state a fresh install is in and not a fault.
//
// The FOUR states it covers share one response because they share one meaning
// for the client: this is not an empty repository, retry after fixing the named
// cause, and do not treat the absence of data as data. Which of the four holds
// is carried in the response details rather than in the status code, because
// RepoState is the field a client branches on, and the four recoveries differ:
// set a password, correct a password, check the remote or the mount, or repair
// the settings.
//
// IT IS A POSITIVE WHITELIST AND IT IS SHARED, which is the hazard to know
// about before adding a state to RepoState. Its callers are listSnapshots and
// previewSnapshot. A new state that is not named here falls OUT of it silently
// — the function keeps returning false, nothing fails to compile, and no test
// goes red — and both callers then run restic anyway and answer a 500 where
// they should have answered a named 503. That is how password_missing and
// wrong_password would have shipped as "Failed to preview snapshot"
// (agent-os-l04z). Extending this helper rather than branching in each caller
// is deliberate: it fixes both callers at once and leaves ONE list to keep in
// step with the RepoState constants.
func repoCouldNotBeRead(av services.BackupAvailability) bool {
	return av.RepoState == services.RepoStateUnreachable ||
		av.RepoState == services.RepoStateSettingsUnreadable ||
		av.RepoState == services.RepoStatePasswordMissing ||
		av.RepoState == services.RepoStateWrongPassword ||
		av.RepoState == services.RepoStateLocked
}

// repoUninitialized builds the 409 a repository that does not exist yet earns.
//
// It is a separate shape from repoFault's 503 because the two call for opposite
// actions: this state is fixed by CREATING a repository, and the unreachable
// one must never be (agent-os-81vr). The state travels in details.repoState
// alongside the cause sentence, exactly as repoFault does, so a client branches
// on one field in both cases.
func repoUninitialized(av services.BackupAvailability) *models.AppError {
	return models.NewAppErrorWithDetails(
		http.StatusConflict,
		models.ErrBackupRepoUninitialized,
		av.Message,
		gin.H{"repoState": av.RepoState},
	)
}

// engineUnavailable builds the 409 an absent engine binary earns. It is the
// ONE builder for BACKUP_UNAVAILABLE, and every one of its six emission sites
// goes through it.
//
// It exists because those six sites had drifted into two shapes for one code —
// five bare, one carrying details.cause — which is the defect this wave was
// filed about, at one remove: a client branching on details.cause would have
// had to know WHICH endpoint it had asked in order to know whether the field
// would be there. One state, one shape; one code, one shape.
//
// The cause is DERIVED from the same value that produced the Message rather
// than hardcoded per call site, and that is the point rather than tidiness.
// Available() sets the restic sentence and returns EARLY, so when both binaries
// are absent the Message is restic's even at the two rclone-guarded sites. A
// hardcoded "rclone_missing" at cloudTest would then contradict the very
// sentence it ships beside. Deriving both from one value makes them incapable
// of disagreeing, which is the property this wave exists to restore.
func engineUnavailable(av services.BackupAvailability) *models.AppError {
	// Mirrors Available()'s own branch order, which is what keeps cause and
	// Message in lockstep.
	cause := "rclone_missing"
	if !av.ResticPresent {
		cause = "restic_missing"
	}
	return models.NewAppErrorWithDetails(
		http.StatusConflict,
		"BACKUP_UNAVAILABLE",
		av.Message,
		gin.H{"cause": cause},
	)
}

// repoFault builds the 503 a repository that could not be read earns, carrying
// both the state a client branches on and the sentence CheckRepository already
// computed and that every caller used to throw away.
func repoFault(av services.BackupAvailability) *models.AppError {
	return models.NewAppErrorWithDetails(
		http.StatusServiceUnavailable,
		models.ErrBackupRepoUnreachable,
		av.Message,
		gin.H{"repoState": av.RepoState},
	)
}

// listSnapshots answers with one explicit branch per repository state. There is
// no fall-through: every state below either returns a named fault or reaches
// the listing, and the empty 200 at the end belongs to exactly one of them.
//
// The empty 200 is reserved for repositories that genuinely hold no snapshots
// for this stack. Answering any fault the same way is indistinguishable from
// "you have never taken a backup", and the obvious next action from that screen
// — initialise a repository — is the destructive-adjacent one (agent-os-81vr).
func (h *BackupHandler) listSnapshots(c *gin.Context) {
	// stackId becomes restic's --tag value. It is held to the stack-ID charset
	// rather than resolved against the stacks table (agent-os-qh3g): deleting a
	// stack leaves its snapshots in the repository, and a re-IDed stack leaves
	// snapshots under its old ID, so an ID with no stacks row can still name
	// real snapshots. The charset matters beyond tidiness — restic reads a comma
	// in a tag as an AND of two tags. Empty means "no filter, list everything".
	stackID := c.Query("stackId")
	if stackID != "" && (len(stackID) > maxStackIDLen || !middleware.ValidateStackID(stackID)) {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"Invalid stack ID",
		))
		return
	}

	av := h.svc.Available()
	if !av.ResticPresent {
		// Was an empty 200, which is the same defect agent-os-81vr fixed six
		// lines below and its close sweep never looked upward to find
		// (agent-os-9f5c). Note what is NOT known on this path: Available()
		// only tests whether a binary path is non-empty, and the return happens
		// before CheckRepository, so repository reachability has not been
		// asked. The answer says restic is missing and claims nothing about the
		// repository, which is why it carries details.cause rather than a
		// repoState it does not have.
		c.JSON(http.StatusConflict, engineUnavailable(av))
		return
	}

	repoStatus := h.svc.CheckRepository(c.Request.Context())
	if repoCouldNotBeRead(repoStatus) {
		c.JSON(http.StatusServiceUnavailable, repoFault(repoStatus))
		return
	}
	if repoStatus.RepoState == services.RepoStateUninitialized {
		// SHORT-CIRCUITED BEFORE restic is invoked, and the ordering is the
		// fix, not a detail. CheckRepository has ALREADY established this state
		// by reading restic's exit 10; calling restic again to rediscover it
		// produces exit 10 a second time, which ListSnapshots wraps into an
		// error and this handler answered with 500 "Failed to list snapshots"
		// — a server fault reported for an ordinary fresh-install state
		// (agent-os-rg8h).
		//
		// A comment here used to claim this state fell through to the same
		// empty list a fresh install has always seen. It never did. MEASURED
		// with restic 0.18.0: `snapshots --json` and `snapshots --quiet` BOTH
		// exit 10 against a path holding no repository, so nothing suppressed
		// it on the listing path.
		c.JSON(http.StatusConflict, repoUninitialized(repoStatus))
		return
	}

	snapshots, err := h.listSnapshotsViaRestic(c.Request.Context(), stackID)
	if err != nil {
		h.internalError(c, "Failed to list snapshots", err)
		return
	}
	if snapshots == nil {
		snapshots = []models.BackupSnapshot{}
	}
	c.JSON(http.StatusOK, snapshots)
}

func (h *BackupHandler) previewSnapshot(c *gin.Context) {
	snapshotID := c.Param("snapshotId")

	if !validSnapshotIDRegex.MatchString(snapshotID) {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"Invalid snapshot ID",
		))
		return
	}

	av := h.svc.Available()
	if !av.ResticPresent {
		c.JSON(http.StatusConflict, engineUnavailable(av))
		return
	}

	repoStatus := h.svc.CheckRepository(c.Request.Context())
	if repoCouldNotBeRead(repoStatus) {
		c.JSON(http.StatusServiceUnavailable, repoFault(repoStatus))
		return
	}
	if repoStatus.RepoState == services.RepoStateUninitialized {
		// This was a 404 NOT_FOUND, on the argument that no repository exists
		// so the snapshot really is absent. That argument is answered rather
		// than ignored, and it loses on two counts.
		//
		// First, the sentence it shipped — "Backup repository has not been
		// initialised" — is a statement about the REPOSITORY, not about this
		// snapshot id, so the 404 was already describing a different resource
		// than the one the status referred to.
		//
		// Folding this into 409 did not by itself free 404 to mean "an id that
		// names no snapshot": it left the handler with no 404 at all, and an
		// unknown id answered 500. agent-os-uh8y added that 404 separately,
		// below, where restic has actually been asked about the snapshot.
		//
		// Second, the 404's own goal was to name the cause that holds instead of
		// enumerating candidates — and at the time, 404 was the status that
		// defeated it, because classifyError replaced message with a fixed
		// string on 404 while preserving it on 409. THAT ARGUMENT NO LONGER
		// HOLDS: agent-os-mc4i made the 404 arm read the backend's message too.
		// It is recorded rather than deleted because it is why the change was
		// made. The first argument above is untouched by that and still decides
		// this on its own, as does the last one below.
		//
		// It is also the same CheckRepository value listSnapshots answers with
		// this exact shape. Two codes for one state in one handler file is the
		// defect agent-os-rg8h was filed about, not a nuance worth keeping.
		c.JSON(http.StatusConflict, repoUninitialized(repoStatus))
		return
	}

	entries, err := h.previewSnapshotViaRestic(c.Request.Context(), snapshotID)
	if err != nil {
		if h.snapshotAbsent(c.Request.Context(), snapshotID) {
			c.JSON(http.StatusNotFound, models.NewAppError(
				http.StatusNotFound,
				models.ErrNotFound,
				fmt.Sprintf("Snapshot %s not found in the backup repository", snapshotID),
			))
			return
		}
		h.internalError(c, "Failed to preview snapshot", err)
		return
	}
	if entries == nil {
		entries = []string{}
	}
	c.JSON(http.StatusOK, gin.H{"entries": entries})
}

// ───────────────────────────────────────────
// Operations — durable kickoff handlers
// ───────────────────────────────────────────

// runBackupRequest is the POST /backups/run request body.
type runBackupRequest struct {
	StackIDs []string `json:"stackIds"`
	DryRun   bool     `json:"dryRun"`
}

// runBackup handles POST /backups/run.
//
// The operation is started immediately on a detached goroutine via
// BackupRunnerRegistry.LaunchBackup. A BackupRun DB record is created with
// status="running" before returning 202, so the run is durable even if no WS
// client ever connects.
func (h *BackupHandler) runBackup(c *gin.Context) {
	var req runBackupRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"Invalid request body",
		))
		return
	}

	if err := h.requireAvailable(c); err != nil {
		return
	}

	runID, err := h.registry.LaunchBackup(req.StackIDs, req.DryRun)
	if err != nil {
		h.respondForLaunchError(c, "backup run", err)
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"runId": runID,
		"wsUrl": "/ws/backups/run/" + runID,
	})
}

// runSyncRequest is the optional POST /backups/sync request body.
// AllowDeleteCount is the remote delete count the operator confirmed after
// GET /backups/sync/preflight showed it above the cap (agent-os-z91e.9); 0 or
// an absent body means no confirmation, so the sync stops at the cap.
type runSyncRequest struct {
	AllowDeleteCount int `json:"allowDeleteCount"`
}

func (h *BackupHandler) runSync(c *gin.Context) {
	var req runSyncRequest
	if err := c.ShouldBindJSON(&req); (err != nil && !errors.Is(err, io.EOF)) || req.AllowDeleteCount < 0 {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"Invalid request body",
		))
		return
	}

	if err := h.requireAvailable(c); err != nil {
		return
	}

	runID, err := h.registry.LaunchSync(req.AllowDeleteCount)
	if err != nil {
		h.respondForLaunchError(c, "sync", err)
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"runId": runID,
		"wsUrl": "/ws/backups/sync/" + runID,
	})
}

// syncPreflight handles GET /backups/sync/preflight: it counts the remote
// files a sync would delete, without syncing. It refuses while another backup
// operation runs (requireAvailable), like POST /backups/sync, so it never
// counts a repository that a backup or prune is changing; the sync counts
// again under the global guard regardless.
func (h *BackupHandler) syncPreflight(c *gin.Context) {
	if err := h.requireAvailable(c); err != nil {
		return
	}
	if av := h.svc.Available(); !av.RclonePresent {
		c.JSON(http.StatusConflict, engineUnavailable(av))
		return
	}

	pf, err := h.svc.SyncPreflight(c.Request.Context())
	if errors.Is(err, services.ErrRcloneRemoteNotConfigured) {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"rclone remote is not configured",
		))
		return
	}
	if err != nil {
		handleError(c, models.NewAppErrorWithCause(
			http.StatusBadGateway,
			"SYNC_PREFLIGHT_FAILED",
			"Could not count the remote files a sync would delete: "+err.Error(),
			err,
		))
		return
	}
	c.JSON(http.StatusOK, SyncPreflightResponse{RemoteOnly: pf.RemoteOnly, Cap: pf.Cap})
}

// runRestoreRequest is the POST /backups/restore request body.
//
// Target is not used: it is bound only so a caller that still sends one gets a
// 400 instead of having it silently ignored (agent-os-z91e.48).
type runRestoreRequest struct {
	StackID    string `json:"stackId"`
	SnapshotID string `json:"snapshotId"`
	Target     string `json:"target"`
	Confirm    bool   `json:"confirm"`
}

// runRestore handles POST /backups/restore.
//
// The restore is destructive. A BackupRun DB record is persisted before
// the 202 response is sent, and execution runs on context.Background() so a
// WS client disconnect cannot abort it mid-flight.
func (h *BackupHandler) runRestore(c *gin.Context) {
	var req runRestoreRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"Invalid request body",
		))
		return
	}

	// A restore writes a snapshot's files into the stack folder: refused
	// while env values are locked (agent-os-h71i).
	if refuseLocked(c, "restore a backup", lockedRestoreReason) {
		return
	}

	if req.StackID == "" || req.SnapshotID == "" {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"stackId and snapshotId are required",
		))
		return
	}

	// The target parameter is gone: a restore always restores the whole stack
	// into its own directory. Refuse it rather than ignore it, so a caller that
	// relied on it learns that now (agent-os-z91e.48).
	if req.Target != "" {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"The target parameter was removed: a restore always restores the whole stack into its own directory. Remove target from the request.",
		))
		return
	}

	// Not an argv guard: RunRestore only hands restic an id that restic itself
	// listed for this stack (validateSnapshotBelongsToStack). This answers a
	// malformed id with a 400 up front instead of a 202 and a failed run
	// (agent-os-tyl6).
	if !validSnapshotIDRegex.MatchString(req.SnapshotID) {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"Invalid snapshot ID",
		))
		return
	}

	// Restore is destructive: require explicit confirmation.
	if !req.Confirm {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			"CONFIRMATION_REQUIRED",
			"Destructive operation: set confirm=true to proceed",
		))
		return
	}

	if _, err := h.db.GetStack(req.StackID); err != nil {
		// agent-os-7lg1: a fault here must not become a silent 404. That split
		// is made once now, in handleDBError (respond.go), on the typed
		// errdefs.ErrNotFound that only internal/database can mint
		// (agent-os-ymyc). Wire shape unchanged: 404 STACK_NOT_FOUND
		// "Stack not found" for an absent stack, 500 with this message for a
		// fault.
		handleDBError(c, err, "Failed to load stack")
		return
	}

	if err := h.requireAvailable(c); err != nil {
		return
	}

	runID, err := h.registry.LaunchRestore(req.StackID, req.SnapshotID)
	if err != nil {
		h.respondForLaunchError(c, "restore", err)
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"runId": runID,
		"wsUrl": "/ws/backups/restore/" + runID,
	})
}

// runDRRestoreRequest is the POST /backups/dr-restore request body.
//
// The restore destination is intentionally NOT accepted from the client: it is
// derived server-side under DataDir by the backup service. A client-supplied
// path previously flowed into `rclone sync`, allowing arbitrary host-path
// overwrite (finding C1). Any localRepoPath field a client sends is ignored.
type runDRRestoreRequest struct {
	Confirm bool `json:"confirm"`
}

func (h *BackupHandler) runDRRestore(c *gin.Context) {
	var req runDRRestoreRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"Invalid request body",
		))
		return
	}

	// A DR restore pulls the repository and restores every stack: refused
	// while env values are locked (agent-os-h71i).
	if refuseLocked(c, "run a disaster-recovery restore", lockedDRRestoreReason) {
		return
	}

	if !req.Confirm {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			"CONFIRMATION_REQUIRED",
			"Destructive operation: set confirm=true to proceed",
		))
		return
	}

	av := h.svc.Available()
	if !av.RclonePresent {
		// av.Message, not a literal. Forwarding it was a REGRESSION until
		// Available() was given a cause for the rclone-absent case: it used to
		// set a Message only for missing restic, so the two rclone sites would
		// have replaced a true-if-generic sentence with an empty string — this
		// wave's own class, introduced by the fix for it. The cause exists now
		// and is pinned by TestAvailable_ResticPresentOnly.
		c.JSON(http.StatusConflict, engineUnavailable(av))
		return
	}

	if h.svc.IsBusy() {
		c.JSON(http.StatusConflict, models.NewAppError(
			http.StatusConflict,
			"BACKUP_BUSY",
			"A backup operation is already in progress",
		))
		return
	}

	runID, err := h.registry.LaunchDRRestore()
	if err != nil {
		h.respondForLaunchError(c, "DR restore", err)
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"runId": runID,
		"wsUrl": "/ws/backups/dr-restore/" + runID,
	})
}

// runPruneRequest is the POST /backups/prune request body.
type runPruneRequest struct {
	Confirm bool `json:"confirm"`
	DryRun  bool `json:"dryRun"`
}

func (h *BackupHandler) runPrune(c *gin.Context) {
	var req runPruneRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"Invalid request body",
		))
		return
	}

	// A prune deletes snapshots: it needs the password, as a retention
	// change does (agent-os-h71i, orch-dm-61 ruling).
	if refuseLocked(c, "prune backups", lockedPruneReason) {
		return
	}

	if !req.Confirm && !req.DryRun {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			"CONFIRMATION_REQUIRED",
			"Destructive operation: set confirm=true (or dryRun=true) to proceed",
		))
		return
	}

	if err := h.requireAvailable(c); err != nil {
		return
	}

	runID, err := h.registry.LaunchPrune(req.DryRun)
	if err != nil {
		h.respondForLaunchError(c, "prune", err)
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"runId": runID,
		"wsUrl": "/ws/backups/prune/" + runID,
	})
}

// runVerifyRequest is the POST /backups/verify request body. An absent or
// empty readDataSubset means services.DefaultVerifyReadDataSubset.
type runVerifyRequest struct {
	ReadDataSubset string `json:"readDataSubset"`
}

// runVerify starts a repository integrity verification (agent-os-j1jw).
//
// Unlike runPrune this needs no confirm flag: the operation only READS the
// repository. What it costs is time, and the subset bounds that.
func (h *BackupHandler) runVerify(c *gin.Context) {
	var req runVerifyRequest
	// An empty body is legitimate here (every field is optional), and
	// ShouldBindJSON reports io.EOF for one, so that case is admitted rather
	// than rejected as malformed.
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"Invalid request body",
		))
		return
	}

	// Validated here, before the run row exists, so a malformed subset is a
	// 400 rather than a 202 followed by a run that fails for a caller error.
	if _, err := services.ValidateVerifySubset(req.ReadDataSubset); err != nil {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			err.Error(),
		))
		return
	}

	// requireAvailable also answers 409 BACKUP_BUSY while another backup
	// operation runs, before a run row exists. That matters for a check:
	// `restic check` locks the repository exclusively, so one started now
	// either fails on that lock (a false "integrity check failed") or makes the
	// running backup fail; see services.VerifyRepositoryData. A launch that
	// loses the race after this is finalised skipped, never failed.
	if err := h.requireAvailable(c); err != nil {
		return
	}

	runID, _, err := h.registry.LaunchVerify(req.ReadDataSubset, services.TriggerManual)
	if err != nil {
		h.respondForLaunchError(c, "verify", err)
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"runId": runID,
		"wsUrl": "/ws/backups/verify/" + runID,
	})
}

// ───────────────────────────────────────────
// Repo init & cloud test
// ───────────────────────────────────────────

func (h *BackupHandler) repoInit(c *gin.Context) {
	// Initialising a repository needs the password (agent-os-h71i).
	if refuseLocked(c, "initialise a backup repository", lockedRepoInitReason) {
		return
	}

	av := h.svc.Available()
	if !av.ResticPresent {
		c.JSON(http.StatusConflict, engineUnavailable(av))
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Minute)
	defer cancel()

	repoStatus := h.svc.CheckRepository(ctx)
	if repoStatus.RepoState == services.RepoStateOK {
		c.JSON(http.StatusOK, gin.H{"initialized": true})
		return
	}
	// Creating a repository is only correct when there is none, and the guard
	// stays a NEGATIVE test for that one state rather than a whitelist of the
	// states it refuses. That is deliberate and load-bearing: every RepoState
	// added later is refused here automatically, with no edit and no chance of
	// the silent omission that a positive list invites (repoCouldNotBeRead had
	// exactly that defect). The two states added by agent-os-l04z are refused
	// by this line as written.
	//
	// What is at stake in each refused state: on RepoStateUnreachable a
	// repository may well exist and hold every backup the user has; on
	// RepoStateWrongPassword it certainly does and only the credential is
	// wrong; on RepoStatePasswordMissing nothing has been contacted at all; and
	// on RepoStateSettingsUnreadable we do not even know WHICH repository is
	// configured. Initialising in any of them points every later backup at a
	// new, empty repository while the real one still exists. This is the
	// coupling CheckRepository's own docblock flags, and it is why this branch
	// is narrower than the !RepoReachable it replaced (agent-os-81vr).
	if repoStatus.RepoState != services.RepoStateUninitialized {
		c.JSON(http.StatusServiceUnavailable, repoFault(repoStatus))
		return
	}

	restic, err := h.svc.NewResticManager()
	if err != nil {
		h.internalError(c, "Failed to read backup settings", err)
		return
	}

	if err := restic.EnsureRepository(ctx); err != nil {
		h.internalError(c, "Failed to initialise repository", err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"initialized": true})
}

func (h *BackupHandler) cloudTest(c *gin.Context) {
	av := h.svc.Available()
	if !av.RclonePresent {
		// av.Message, not a literal. Forwarding it was a REGRESSION until
		// Available() was given a cause for the rclone-absent case: it used to
		// set a Message only for missing restic, so the two rclone sites would
		// have replaced a true-if-generic sentence with an empty string — this
		// wave's own class, introduced by the fix for it. The cause exists now
		// and is pinned by TestAvailable_ResticPresentOnly.
		c.JSON(http.StatusConflict, engineUnavailable(av))
		return
	}

	bc, err := h.svc.ResolveConfig()
	if err != nil {
		h.internalError(c, "Failed to read backup settings", err)
		return
	}

	if bc.RcloneRemote == "" {
		c.JSON(http.StatusBadRequest, models.NewAppError(
			http.StatusBadRequest,
			models.ErrValidation,
			"rclone remote is not configured",
		))
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()

	rclone, err := h.svc.NewRcloneManager()
	if err != nil {
		h.internalError(c, "Failed to read backup settings", err)
		return
	}
	if err := rclone.TestConnectivity(ctx, bc.RcloneRemote); err != nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ───────────────────────────────────────────
// WebSocket streaming routes
// ───────────────────────────────────────────

// RegisterWSRoutes registers the five backup streaming endpoints on the shared
// wsGroup. Each endpoint upgrades to a WebSocket and attaches to an already-
// running (or finished) durable run via BackupRunnerRegistry.Attach.
//
// Terminal WS frame shapes:
//
//	{"type":"done","outcome":"success"|"partial"|"failed"|"interrupted","reason":"..."}
//	{"type":"refused","reason":"..."}
//
// The done frame's outcome is always the RUN's status. A refused frame is
// not a completion: it is the registry turning THIS viewer away because the
// run already has maxAttachersPerRun live attachers (services/backup_runner.go,
// agent-os-nt0m / agent-os-mjrl). The run itself is unaffected and keeps
// streaming to the admitted viewers; the reason names the limit.
//
// A client disconnect DOES NOT cancel the underlying operation.
func (h *BackupHandler) RegisterWSRoutes(group *gin.RouterGroup, jwtSecret string, authDisabled bool) {
	group.GET("/ws/backups/run/:runId", h.wsAttach(jwtSecret, authDisabled, "backup"))
	group.GET("/ws/backups/sync/:runId", h.wsAttach(jwtSecret, authDisabled, "sync"))
	group.GET("/ws/backups/restore/:runId", h.wsAttach(jwtSecret, authDisabled, "restore"))
	group.GET("/ws/backups/dr-restore/:runId", h.wsAttach(jwtSecret, authDisabled, "dr-restore"))
	group.GET("/ws/backups/prune/:runId", h.wsAttach(jwtSecret, authDisabled, "prune"))
	group.GET("/ws/backups/verify/:runId", h.wsAttach(jwtSecret, authDisabled, "verify"))
}

// wsAttach returns a handler that attaches a WS client to a durable run.
//
// Protocol:
//  1. Upgrade the HTTP connection to WS.
//  2. Look up the run in the registry via Attach.
//  3. Send a {"type":"start","action":"<action>"} frame.
//  4. Replay all buffered log lines as {"type":"data","line":"..."} frames.
//  5. If the attach was refused (per-run attacher bound), send the refused
//     frame and close. If the run is already done, send the done frame and
//     close.
//  6. Otherwise, stream live lines until the run finishes or the client
//     disconnects. The client disconnect closes the WS write loop but does NOT
//     cancel the underlying goroutine.
//  7. When the run finishes, send the terminal done frame.
func (h *BackupHandler) wsAttach(jwtSecret string, authDisabled bool, action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		runID := c.Param("runId")

		// Validate the run exists BEFORE upgrading so a 404 can still be sent as
		// plain HTTP (once upgraded, only WS close frames are possible).
		// nil clientGone: this is an existence check, not a stream. Attach
		// answers it from state alone and starts no forwarder — the real
		// attach below, which has a client to forward to, starts the only one.
		// (Before agent-os-jtax, Attach ignored clientGone and started a
		// forwarder here too, on every attach to a still-running backup: an
		// orphan whose never-closed clientGone meant it could not be stopped.)
		if _, err := h.registry.Attach(runID, nil); err != nil {
			c.JSON(http.StatusNotFound, models.NewAppError(
				http.StatusNotFound,
				models.ErrNotFound,
				"Backup run not found: "+err.Error(),
			))
			return
		}

		// Register so a session revocation (logout, password change) can reach
		// this connection — see SetConnectionManager. Nil cm (not wired) skips
		// registration rather than failing the attach.
		//
		// AddUnmetered (not Add): refusing at the cap here would abandon an
		// already-running durable backup op's only viewer, which is worse than
		// leaving it uncapped, so this must never refuse — but it still must be
		// revocable and must not draw on the budget the other five WS handlers
		// sharing h.cm (logs, monitoring, dashboard, operations, update-jobs)
		// hard-enforce. Before AddUnmetered existed, the soft
		// `if err := h.cm.Add(...); err == nil { defer h.cm.Remove(...) }` here
		// had both costs: a connection whose Add failed (already at cap) was in
		// NO manager and so unrevocable, surviving the user's own logout — and
		// an under-cap connection's Add still incremented userCounts, spending a
		// slot the other five handlers refuse at (agent-os-pu4y, formerly
		// documented as a known limit of agent-os-teop's fix).
		conn, release, err := serveWS(c, h.db, jwtSecret, authDisabled, h.cm, wsRegistration{unmetered: true})
		if err != nil {
			return
		}
		// release() closes the connection and deregisters it, in that order.
		defer release()

		// wsCtx is cancelled on client disconnect; it governs only the write loop.
		// The underlying operation runs on context.Background() and is not affected.
		wsCtx, wsCancel := context.WithCancel(context.Background())
		defer wsCancel()

		// Read pump: cancels wsCtx on disconnect or error; does not cancel the op.
		go func() {
			for {
				if _, _, err := conn.Conn.ReadMessage(); err != nil {
					conn.logReadErr(err)
					wsCancel()
					return
				}
			}
		}()

		go safePingLoop(wsCtx, conn, DefaultPingInterval)

		// Best-effort notification; a write failure here surfaces on the
		// next read/ping and the connection is torn down there.
		_ = safeWriteJSON(conn, gin.H{"type": "start", "action": action}) //nolint:errcheck // Best-effort frame: a write failure surfaces on the next read/ping and the connection is torn down there.

		// Real attach: pass wsCtx.Done() so forwardLive exits promptly on
		// client disconnect instead of blocking on a full buffer (Fix #2).
		attached, err := h.registry.Attach(runID, wsCtx.Done())
		if err != nil {
			// Extremely unlikely (run evicted between pre-flight and here), but
			// handle gracefully by sending a terminal failed frame.
			h.sendDoneFrame(conn, runID, "failed", "run evicted between check and attach")
			return
		}

		// Replay buffered lines.
		for _, line := range attached.ReplayLines {
			if wsCtx.Err() != nil {
				return
			}
			if err := safeWriteJSON(conn, gin.H{"type": "data", "line": line.Line}); err != nil {
				h.logger.Debug("WS write error during replay", "run_id", runID, "error", err)
				return
			}
		}

		// A refused attach is not a completion (agent-os-mjrl): the run is
		// fine, this viewer is over the per-run attacher bound. Say so in its
		// own frame and return BEFORE the Done branch, so sendDoneFrame is
		// never called for a refusal and a done frame keeps exactly one
		// meaning. Attach hands a refused caller no Live channel, and the
		// stream select below would block on that nil channel until the
		// client left: the surplus viewer must not fall through to it.
		if attached.Refused {
			_ = safeWriteJSON(conn, gin.H{"type": "refused", "reason": attached.Reason}) //nolint:errcheck // Best-effort frame: a write failure surfaces on the next read/ping and the connection is torn down there.
			h.logger.Info("Backup WS attach refused at the per-run attacher bound",
				"run_id", runID, "action", action)
			return
		}

		if attached.Done {
			h.sendDoneFrame(conn, runID, attached.Outcome, attached.Reason)
			return
		}

		// Stream live lines until done or disconnect.
		for {
			select {
			case <-wsCtx.Done():
				// Client disconnected — stop writing but the op continues.
				// forwardLive will detect clientGone and exit on its own.
				h.logger.Info("WS client disconnected; op continues",
					"run_id", runID, "action", action)
				return

			case line, ok := <-attached.Live:
				if !ok {
					// Live closing does NOT mean the run finished: forwardLive
					// closes it from a defer on BOTH its exits, the run-done
					// one and the clientGone one. So on a client disconnect
					// this case and the wsCtx.Done() case above become ready
					// at the same instant and Go picks between them uniformly
					// at random — this branch used to run for a live run
					// roughly half the time a client went away, reporting a
					// premature "done" with an empty outcome (agent-os-b53l).
					//
					// The two triggers are distinguishable from here: Live
					// closes on genuine completion ONLY after forwardLive has
					// flushed every buffered line through this same case with
					// ok=true (its <-dr.done branch drains dr.log before
					// returning), so on that path wsCtx is still live when
					// this fires — wsCtx.Err() == nil. On a client
					// disconnect, forwardLive's <-clientGone branch closes
					// Live immediately with no flush, but wsCtx.Done() is
					// exactly what the client's own disconnect just closed —
					// wsCtx.Err() != nil. So a non-nil wsCtx.Err() here means
					// "the client left", and is handled the same way the
					// wsCtx.Done() case above handles it: stop writing, the
					// op continues on its own, nothing to report to a client
					// that is already gone.
					if wsCtx.Err() != nil {
						return
					}
					// Since agent-os-jtax the lookup below is safe when that
					// happens: a nil clientGone starts no forwarder, so this
					// branch can no longer spawn one for a run still in
					// flight.
					outcome, reason := h.outcomeFromRegistry(runID)
					h.sendDoneFrame(conn, runID, outcome, reason)
					return
				}
				if err := safeWriteJSON(conn, gin.H{"type": "data", "line": line.Line}); err != nil {
					h.logger.Debug("WS write error during stream", "run_id", runID, "error", err)
					return
				}
			}
		}
	}
}

// outcomeFromRegistry retrieves the terminal outcome for runID from the
// registry (in-memory) or the DB (if evicted).
func (h *BackupHandler) outcomeFromRegistry(runID string) (outcome, reason string) {
	// nil clientGone: this reads terminal state, it never streams, so Attach
	// starts no forwarder. That is a property of Attach, not of the callers —
	// which matters, because this is reachable for a run that is still going.
	// forwardLive closes Live on its clientGone exit as well as on run-done,
	// so on a client disconnect the caller's select sees wsCtx.Done() and a
	// closed Live ready at once and may pick either. (The empty outcome that
	// branch then reports for a live run is a separate cosmetic defect.)
	attached, err := h.registry.Attach(runID, nil)
	if err != nil {
		return "failed", "could not read run outcome: " + err.Error()
	}
	return attached.Outcome, attached.Reason
}

// sendDoneFrame writes the terminal done frame and logs completion.
// Shape: {"type":"done","outcome":"success"|"partial"|"failed"|"interrupted","reason":"..."}
// (the value set, and the separate refused frame, are documented on
// RegisterWSRoutes). Never called for a refused attach.
func (h *BackupHandler) sendDoneFrame(conn *Connection, runID, outcome, reason string) {
	if err := safeWriteJSON(conn, gin.H{
		"type":    "done",
		"outcome": outcome,
		"reason":  reason,
	}); err != nil {
		h.logger.Debug("Failed to write done frame", "run_id", runID, "error", err)
	}
	h.logger.Info("Backup WS operation completed",
		"run_id", runID,
		"outcome", outcome,
	)
}

// ───────────────────────────────────────────
// Private helpers
// ───────────────────────────────────────────

// requireAvailable checks engine availability and the busy flag.
// On failure it writes a 409 response and returns a non-nil error.
func (h *BackupHandler) requireAvailable(c *gin.Context) error {
	av := h.svc.Available()
	if !av.Available {
		err := engineUnavailable(av)
		c.JSON(http.StatusConflict, err)
		return err
	}

	if h.svc.IsBusy() {
		err := models.NewAppError(
			http.StatusConflict,
			"BACKUP_BUSY",
			"A backup operation is already in progress",
		)
		c.JSON(http.StatusConflict, err)
		return err
	}
	return nil
}

func (h *BackupHandler) internalError(c *gin.Context, msg string, err error) {
	// agent-os-ua4y: was a direct c.JSON write, bypassing handleError (and so
	// logServerFault's request_id-correlated ERROR line) for every one of this
	// method's callers at once. h.logger.Error stays: agent-os-2mhb's own
	// precedent is that an already-logging site logs twice rather than losing
	// its existing log line.
	if err != nil {
		h.logger.Error(msg, "error", err)
	}
	handleError(c, models.NewAppErrorWithCause(http.StatusInternalServerError, "INTERNAL_ERROR", msg, err))
}

// respondForLaunchError writes the response for a failed registry.LaunchX
// call. services.ErrRegistryStopping means the server has already begun
// graceful shutdown (see BackupRunnerRegistry.beginStop / agent-os-7a5): that
// is an availability condition a client can retry after the next restart,
// not a server bug, so it gets 503 rather than internalError's 500. Any
// other error (e.g. a DB write failure) keeps the existing 500 behaviour.
func (h *BackupHandler) respondForLaunchError(c *gin.Context, action string, err error) {
	if errors.Is(err, services.ErrRegistryStopping) {
		// agent-os-ua4y: same direct-c.JSON bypass as internalError above.
		handleError(c, models.NewAppErrorWithCause(
			http.StatusServiceUnavailable,
			"SERVER_SHUTTING_DOWN",
			"Server is shutting down; "+action+" cannot be started",
			err,
		))
		return
	}
	h.internalError(c, "Failed to start "+action, err)
}

// listSnapshotsViaRestic builds a ResticManager and returns all snapshots for
// the given tag (empty = all).
func (h *BackupHandler) listSnapshotsViaRestic(ctx context.Context, stackID string) ([]models.BackupSnapshot, error) {
	restic, err := h.svc.NewResticManager()
	if err != nil {
		return nil, err
	}
	return restic.ListSnapshots(ctx, stackID, 0)
}

// snapshotAbsent reports whether a failed preview failed because snapshotID
// names no snapshot (agent-os-uh8y). It is asked only AFTER `restic ls` failed,
// so the happy path pays for no second restic call.
//
// It re-lists rather than reading restic's error, because restic gives "not
// found" no exit code of its own. OBSERVED with restic 0.18.0: `ls` exits 1
// for an unknown prefix ("no matching ID found for prefix"), for an unknown
// full-length id (a storage-backend load error, so the text differs per
// backend) and for "latest" on an empty repository ("no snapshot found"), and
// 1 is also restic's generic fatal exit. Absence is claimed only from a listing
// that SUCCEEDED; a failed listing reports false, so the caller keeps its 500.
//
// Matching mirrors restic's own: an id is a hex prefix of a snapshot's full id,
// and hex is case-insensitive. "latest" is absent only from an empty listing.
func (h *BackupHandler) snapshotAbsent(ctx context.Context, snapshotID string) bool {
	snapshots, err := h.listSnapshotsViaRestic(ctx, "")
	if err != nil {
		return false
	}
	if snapshotID == "latest" {
		return len(snapshots) == 0
	}
	prefix := strings.ToLower(snapshotID)
	for _, s := range snapshots {
		if strings.HasPrefix(strings.ToLower(s.ID), prefix) {
			return false
		}
	}
	return true
}

// previewSnapshotViaRestic runs restic ls and collects the output lines.
func (h *BackupHandler) previewSnapshotViaRestic(ctx context.Context, snapshotID string) ([]string, error) {
	restic, err := h.svc.NewResticManager()
	if err != nil {
		return nil, err
	}

	out := make(chan services.StreamLine, 256)
	done := make(chan error, 1)

	go func() {
		done <- restic.RestorePreview(ctx, snapshotID, out)
		close(out)
	}()

	var entries []string
	for line := range out {
		if line.Line != "" {
			entries = append(entries, line.Line)
		}
	}

	if err := <-done; err != nil {
		return nil, err
	}
	return entries, nil
}

// generateID returns a new UUID string.
func generateID() string {
	return uuid.New().String()
}
