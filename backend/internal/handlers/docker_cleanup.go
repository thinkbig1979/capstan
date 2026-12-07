package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/thinkbig1979/capstan/backend/internal/database"
	"github.com/thinkbig1979/capstan/backend/internal/models"
	"github.com/thinkbig1979/capstan/backend/internal/services"
)

// Scheduled Docker cleanup HTTP surface (agent-os-fn7x.3). Routes are registered
// by ResourcesHandler.RegisterRoutes in resources.go.

const (
	// defaultCleanupHistoryLimit is the page size a request that sends no limit
	// gets, matching defaultBackupHistoryLimit next door.
	defaultCleanupHistoryLimit = 50

	// maxCleanupHistoryLimit is a TRUE cap, not a substituted default: a
	// request for limit=1000 is served 100 rows, never 50.
	//
	// The distinction is the whole point. GetAuditLog (settings.go:1108) reads
	// `if err != nil || pageSize < 1 || pageSize > 100 { pageSize = 50 }`, which
	// SUBSTITUTES the default for anything out of range — so limit=1000 would
	// silently become 50 and a client paging through history would see a page
	// size it never asked for and cannot predict. The precedent copied here is
	// maxBackupHistoryLimit (backup.go:785, applied :829-830).
	//
	// A maximum is not optional on this route. MEASURED against
	// modernc.org/sqlite with `LIMIT 2 -> 2 rows` as the positive control
	// proving the instrument discriminates: `LIMIT -1` and `LIMIT -100` both
	// returned 3 of 3 rows, i.e. ANY negative means "no limit" and returns the
	// whole table. `LIMIT 0` returns 0 rows, which is a different lie — an empty
	// page reported as the history. So the bound below is explicit on both
	// sides, and a non-positive value keeps the default rather than reaching the
	// database. agent-os-s21h is the open bug from /updates/history having no
	// maximum.
	maxCleanupHistoryLimit = 100

	// cleanupInProgressCode and its message answer a manual run that lands while
	// another cleanup holds DockerCleanupService's single-flight guard. The
	// message is what the card shows, so it says what to do next.
	cleanupInProgressCode    = "CLEANUP_IN_PROGRESS"
	cleanupInProgressMessage = "A Docker cleanup is already running. Wait for it to finish, then check the history."
)

// cleanupIntervalRetiredMessage is the 400 a request still sending intervalHours
// gets: an old script that set it would otherwise get a 200 and its interval
// ignored.
const cleanupIntervalRetiredMessage = "intervalHours was removed: automatic cleanup runs at time on days"

// cleanupPolicyResponse is the wire shape of GET/PUT /resources/cleanup/policy.
//
// MinAllowedAgeHours is the SERVER floor, sent so the UI can show what will be
// rejected instead of discovering it on submit.
// Precedent: GetLogRetention returns minRetentionDays alongside the configured
// value (settings.go:442) for exactly this reason.
//
// Time and Days are when automatic cleanup runs, in the server's zone, which
// ServerTimezone and ServerTimeOffset name as the backup settings do
// (agent-os-27xld).
//
// NextRunAt is omitted unless cleanup is enabled AND a timer is armed: an
// enabled policy on a Docker-less host has no scheduler, and a time computed
// for a timer that is not running would promise a run that never comes.
type cleanupPolicyResponse struct {
	Enabled             bool                             `json:"enabled"`
	MinAgeHours         int                              `json:"minAgeHours"`
	Time                string                           `json:"time"`
	Days                []int                            `json:"days"`
	ServerTimezone      string                           `json:"serverTimezone"`
	ServerTimeOffset    string                           `json:"serverTimeOffset"`
	Categories          services.DockerCleanupCategories `json:"categories"`
	AlertThresholdBytes int64                            `json:"alertThresholdBytes"`
	NextRunAt           string                           `json:"nextRunAt,omitempty"`
	MinAllowedAgeHours  int                              `json:"minAllowedAgeHours"`
}

func (h *ResourcesHandler) newCleanupPolicyResponse(p services.DockerCleanupPolicy) cleanupPolicyResponse {
	tzName, tzOffset := services.ServerTimezone()
	resp := cleanupPolicyResponse{
		Enabled:             p.Enabled,
		MinAgeHours:         p.MinAgeHours,
		Time:                p.Time,
		Days:                scheduleDaysForForm(p.Days),
		ServerTimezone:      tzName,
		ServerTimeOffset:    tzOffset,
		Categories:          p.Categories,
		AlertThresholdBytes: p.AlertThresholdBytes,
		MinAllowedAgeHours:  services.MinCleanupAgeHours,
	}
	if p.Enabled && h.cleanupArmer != nil {
		if next := h.cleanupArmer.NextRunAt(); !next.IsZero() {
			resp.NextRunAt = next.UTC().Format(time.RFC3339)
		}
	}
	return resp
}

// cleanupCategoriesRequest is the PUT body's categories object. Every field is
// optional: an absent one leaves the stored switch as it is.
type cleanupCategoriesRequest struct {
	DanglingImages *bool `json:"danglingImages"`
	UnusedImages   *bool `json:"unusedImages"`
	BuildCache     *bool `json:"buildCache"`
	Containers     *bool `json:"containers"`
	Volumes        *bool `json:"volumes"`
	Networks       *bool `json:"networks"`
}

// mergeInto applies the switches the request sets over a resolved set.
func (r *cleanupCategoriesRequest) mergeInto(c *services.DockerCleanupCategories) {
	for _, f := range []struct {
		req *bool
		dst *bool
	}{
		{r.DanglingImages, &c.DanglingImages},
		{r.UnusedImages, &c.UnusedImages},
		{r.BuildCache, &c.BuildCache},
		{r.Containers, &c.Containers},
		{r.Volumes, &c.Volumes},
		{r.Networks, &c.Networks},
	} {
		if f.req != nil {
			*f.dst = *f.req
		}
	}
}

// settingValues returns one SettingValue per switch the request sets. Each
// key is spelled with its constant, not looked up from a table, so the
// settings-key classification guard (database/settings_classification_test.go)
// sees every key this writes.
func (r *cleanupCategoriesRequest) settingValues() []database.SettingValue {
	var values []database.SettingValue
	if r.DanglingImages != nil {
		values = append(values, database.SettingValue{Key: services.SettingDockerCleanupDanglingImages, Value: strconv.FormatBool(*r.DanglingImages)})
	}
	if r.UnusedImages != nil {
		values = append(values, database.SettingValue{Key: services.SettingDockerCleanupUnusedImages, Value: strconv.FormatBool(*r.UnusedImages)})
	}
	if r.BuildCache != nil {
		values = append(values, database.SettingValue{Key: services.SettingDockerCleanupBuildCache, Value: strconv.FormatBool(*r.BuildCache)})
	}
	if r.Containers != nil {
		values = append(values, database.SettingValue{Key: services.SettingDockerCleanupContainers, Value: strconv.FormatBool(*r.Containers)})
	}
	if r.Volumes != nil {
		values = append(values, database.SettingValue{Key: services.SettingDockerCleanupVolumes, Value: strconv.FormatBool(*r.Volumes)})
	}
	if r.Networks != nil {
		values = append(values, database.SettingValue{Key: services.SettingDockerCleanupNetworks, Value: strconv.FormatBool(*r.Networks)})
	}
	return values
}

// cleanupNoCategoryMessage answers an enabled policy with every category off,
// which would arm a schedule that removes nothing.
const cleanupNoCategoryMessage = "Turn on at least one category, or turn automatic cleanup off"

// getCleanupPolicy serves GET /resources/cleanup/policy.
//
// An ABSENT policy returns the defaults — that is the disabled-by-default state
// every fresh install is in (FR7). An UNREADABLE one returns 500 rather than
// rendering "disabled", because a policy page showing "off" during a database
// fault is indistinguishable from an operator having turned it off, and the only
// other symptom is the disk filling. ResolveDockerCleanupPolicy draws that line
// (it maps errdefs.ErrNotFound, and only that, to the default); this handler just
// honours it. Same rule as upsertAutoUpdatePolicy (updates.go:890-895,
// agent-os-1gqn) and GetLogRetention (settings.go, agent-os-r1kc).
func (h *ResourcesHandler) getCleanupPolicy(c *gin.Context) {
	policy, err := services.ResolveDockerCleanupPolicy(h.db)
	if err != nil {
		slog.Error("Failed to read the Docker cleanup policy", "error", err)
		handleError(c, models.NewAppErrorWithCause(http.StatusInternalServerError, "INTERNAL_ERROR",
			"Failed to read the Docker cleanup policy", err))
		return
	}
	c.JSON(http.StatusOK, h.newCleanupPolicyResponse(policy))
}

// updateCleanupPolicy serves PUT /resources/cleanup/policy. Every field is
// optional so a client can change one without knowing the others; at least one
// must be present.
//
// Validation happens BEFORE any write, so a request carrying one good and one
// bad field stores neither. The alternative — validate-and-write per field —
// leaves the policy half applied, which is worse than rejecting the whole
// request.
func (h *ResourcesHandler) updateCleanupPolicy(c *gin.Context) {
	var req struct {
		Enabled             *bool                     `json:"enabled"`
		MinAgeHours         *int                      `json:"minAgeHours"`
		Time                *string                   `json:"time"`
		Days                *[]int                    `json:"days"`
		Categories          *cleanupCategoriesRequest `json:"categories"`
		AlertThresholdBytes *int64                    `json:"alertThresholdBytes"`
		// Retired with the interval schedule (agent-os-27xld). Decoded only so
		// a request that still sends it is refused rather than ignored.
		IntervalHours *json.RawMessage `json:"intervalHours"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		handleError(c, models.NewAppError(http.StatusBadRequest, models.ErrValidation, "Invalid request body"))
		return
	}
	if req.IntervalHours != nil {
		handleError(c, models.NewAppError(http.StatusBadRequest, models.ErrValidation, cleanupIntervalRetiredMessage))
		return
	}
	if req.Enabled == nil && req.MinAgeHours == nil && req.Time == nil && req.Days == nil &&
		req.Categories == nil && req.AlertThresholdBytes == nil {
		handleError(c, models.NewAppError(http.StatusBadRequest, models.ErrValidation,
			"Provide at least one of enabled, minAgeHours, time, days, categories or alertThresholdBytes"))
		return
	}

	// The server floor is enforced here rather than trusted from the client. The
	// age floor is this feature's ONLY retention mechanism, and a prune is
	// irreversible, so the API rejects a value below it instead of quietly
	// clamping: an operator who asked for 0 and was given 1 would believe 0 was
	// stored. (The service clamps as well, as defence in depth — that clamp is
	// fn7x.2's and is not the operator-facing contract.)
	if req.MinAgeHours != nil && !validCleanupMinAge(c, *req.MinAgeHours) {
		return
	}
	daysCSV, err := validateScheduleTimeDays(req.Time, req.Days)
	if err != nil {
		handleError(c, models.NewAppError(http.StatusBadRequest, models.ErrValidation, err.Error()))
		return
	}
	if req.AlertThresholdBytes != nil &&
		(*req.AlertThresholdBytes < 0 || *req.AlertThresholdBytes > services.MaxCleanupAlertThresholdBytes) {
		handleError(c, models.NewAppError(http.StatusBadRequest, models.ErrValidation,
			"alertThresholdBytes must be between 0 and "+strconv.FormatInt(services.MaxCleanupAlertThresholdBytes, 10)))
		return
	}

	// Capture the pre-write policy so the re-arm below fires only on a change that
	// actually moves the timer. handlers/settings.go is the precedent: it
	// restarts the scan scheduler only when the interval really changed.
	//
	// A read fault here is NOT folded silently into the re-arm decision. It is
	// logged and then treated as "re-arm anyway", because failing to re-arm an
	// operator who just opted in is the worse of the two errors -- but a fault
	// that only ever widens a branch, with nothing said, is the softened-error
	// shape backend/tools/geterrors exists to catch, and the same lie
	// getCleanupPolicy refuses to tell.
	before, beforeErr := services.ResolveDockerCleanupPolicy(h.db)

	// The all-off rule is about the policy AFTER this request, which merges the
	// request over what is stored. A request that touches enabled or categories
	// cannot be checked against a policy that could not be read, so it is
	// refused rather than stored unchecked. Other fields keep the "re-arm anyway"
	// path below: the rule does not depend on them.
	if req.Enabled != nil || req.Categories != nil {
		if beforeErr != nil {
			slog.Error("Refusing a Docker cleanup policy change: the current policy could not be read, so the change cannot be checked", "error", beforeErr)
			handleError(c, models.NewAppErrorWithCause(http.StatusInternalServerError, "INTERNAL_ERROR",
				"Failed to read the Docker cleanup policy", beforeErr))
			return
		}
		enabled := before.Enabled
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		cats := before.Categories
		if req.Categories != nil {
			req.Categories.mergeInto(&cats)
		}
		if enabled && !cats.AnyOn() {
			handleError(c, models.NewAppError(http.StatusBadRequest, models.ErrValidation, cleanupNoCategoryMessage))
			return
		}
	}

	if beforeErr != nil {
		slog.Error("Could not read the previous Docker cleanup policy; re-arming the cleanup timer unconditionally",
			"error", beforeErr)
	}

	applied := gin.H{}
	var values []database.SettingValue
	if req.Enabled != nil {
		values = append(values, database.SettingValue{Key: services.SettingDockerCleanupEnabled, Value: strconv.FormatBool(*req.Enabled)})
		applied["enabled"] = *req.Enabled
	}
	if req.MinAgeHours != nil {
		values = append(values, database.SettingValue{Key: services.SettingDockerCleanupMinAgeHours, Value: strconv.Itoa(*req.MinAgeHours)})
		applied["minAgeHours"] = *req.MinAgeHours
	}
	if req.Time != nil {
		values = append(values, database.SettingValue{Key: services.SettingDockerCleanupTime, Value: *req.Time})
		applied["time"] = *req.Time
	}
	if req.Days != nil {
		values = append(values, database.SettingValue{Key: services.SettingDockerCleanupDays, Value: daysCSV})
		applied["days"] = daysCSV
	}
	if req.Categories != nil {
		values = append(values, req.Categories.settingValues()...)
		applied["categories"] = *req.Categories
	}
	if req.AlertThresholdBytes != nil {
		values = append(values, database.SettingValue{Key: services.SettingDockerCleanupAlertThresholdBytes, Value: strconv.FormatInt(*req.AlertThresholdBytes, 10)})
		applied["alertThresholdBytes"] = *req.AlertThresholdBytes
	}
	// One transaction, so a storage fault cannot store half a policy
	// (agent-os-u0nd).
	if err := h.db.SetSettings(values); err != nil {
		h.cleanupSettingWriteFailed(c, err)
		return
	}

	logActionFromContext(h.actionLog, c, nil, services.ActionUpdateSettings, applied)

	// Re-arm the timer from what was just stored, so opting in takes effect now
	// rather than at the next process restart -- but ONLY on a change that moves
	// the timer: a request touching only minAgeHours has nothing to re-arm.
	// Nil on a Docker-less host, where there is nothing to arm.
	if h.cleanupArmer != nil {
		timerMoved := beforeErr != nil ||
			(req.Enabled != nil && *req.Enabled != before.Enabled) ||
			(req.Time != nil && *req.Time != before.Time) ||
			(req.Days != nil && daysCSV != before.Days)
		if timerMoved {
			h.cleanupArmer.StartFromPolicy()
		}
	}

	policy, err := services.ResolveDockerCleanupPolicy(h.db)
	if err != nil {
		// The write succeeded; only the read-back failed. Say so rather than
		// reporting a failed update.
		slog.Error("Stored the Docker cleanup policy but could not read it back", "error", err)
		handleError(c, models.NewAppErrorWithCause(http.StatusInternalServerError, "INTERNAL_ERROR",
			"The Docker cleanup policy was saved but could not be read back", err))
		return
	}
	c.JSON(http.StatusOK, h.newCleanupPolicyResponse(policy))
}

func (h *ResourcesHandler) cleanupSettingWriteFailed(c *gin.Context, err error) {
	// The error names the setting KEY that failed (SetSettings wraps it), which
	// is what makes the failure actionable; keys are not secret and the value
	// never reaches the message.
	slog.Error("Failed to store the Docker cleanup policy", "error", err)
	handleError(c, models.NewAppErrorWithCause(http.StatusInternalServerError, "INTERNAL_ERROR",
		"Failed to store the Docker cleanup policy", err))
}

// previewCleanup serves POST /resources/cleanup/preview: what a run WOULD remove,
// removing nothing.
//
// POST rather than GET even though it mutates nothing: it takes a body (the
// candidate floor an operator is trying out before saving it) and it makes a
// Docker API call, so it is not cacheable in the way a GET implies.
//
// minAgeHours in the body is optional and defaults to the stored policy. When
// present it is validated against the same server floor the PUT uses, through
// the same code path, so "what will this floor remove" cannot be asked for a
// floor the policy could never hold.
func (h *ResourcesHandler) previewCleanup(c *gin.Context) {
	if h.cleanup == nil {
		respondDockerErr(c, services.ErrDockerUnavailable, http.StatusServiceUnavailable,
			"DOCKER_UNAVAILABLE", DockerUnavailableMessage)
		return
	}

	minAge, ok := h.cleanupMinAgeFromRequest(c)
	if !ok {
		return
	}
	// The preview lists the categories the stored policy has switched on,
	// the ones a run would remove. An unreadable policy refuses, as the run
	// does.
	policy, err := services.ResolveDockerCleanupPolicy(h.db)
	if err != nil {
		slog.Error("Failed to read the Docker cleanup policy", "error", err)
		handleError(c, models.NewAppErrorWithCause(http.StatusInternalServerError, "INTERNAL_ERROR",
			"Failed to read the Docker cleanup policy", err))
		return
	}

	preview, err := h.cleanup.PreviewCategories(c.Request.Context(), minAge, policy.Categories)
	if err != nil {
		slog.Error("Failed to preview the Docker cleanup", "error", err)
		respondDockerErr(c, err, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to preview the Docker cleanup")
		return
	}
	c.JSON(http.StatusOK, preview)
}

// runCleanup serves POST /resources/cleanup/run: a cleanup now, on the operator's
// say-so.
//
// It runs whether or not the schedule is enabled. `enabled` governs the TICK; a
// manual run is an operator explicitly asking, which is the same distinction
// POST /resources/images/prune already embodies.
//
// IT LEAVES AN AUDIT TRAIL AND BROADCASTS, because it is destructive. All ten
// sibling mutations in resource_mutations.go log ActionPrune and the prune routes
// also broadcast resource_changed; a scheduled-cleanup run that left no trail
// while a manual image prune left one is the first inconsistency an operator
// hits.
func (h *ResourcesHandler) runCleanup(c *gin.Context) {
	if h.cleanup == nil {
		respondDockerErr(c, services.ErrDockerUnavailable, http.StatusServiceUnavailable,
			"DOCKER_UNAVAILABLE", DockerUnavailableMessage)
		return
	}

	minAge, ok := h.cleanupMinAgeFromRequest(c)
	if !ok {
		return
	}

	// The run's lifetime belongs to the run, not to the request (safe-defaults
	// rule 15): closing the tab must not abort a prune halfway, leaving the
	// build-cache half undone. The timeout is what bounds it instead, and it
	// matters more now that Execute holds a single-flight guard: an unbounded
	// manual run would block every scheduled tick behind it (agent-os-yicu).
	// A manual run removes the categories the policy has switched on, read
	// here even when the body supplied the floor. An unreadable policy refuses,
	// like the floor read in cleanupMinAgeFromRequest: running at default
	// categories would remove what an operator may have turned off.
	policy, err := services.ResolveDockerCleanupPolicy(h.db)
	if err != nil {
		slog.Error("Failed to read the Docker cleanup policy", "error", err)
		handleError(c, models.NewAppErrorWithCause(http.StatusInternalServerError, "INTERNAL_ERROR",
			"Failed to read the Docker cleanup policy", err))
		return
	}

	// A run removes images and build cache: the host summary must not show
	// them for up to 30 s afterwards (agent-os-yyat).
	defer h.invalidateHostSpace()
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), services.DockerCleanupRunTimeout)
	defer cancel()
	run, err := h.cleanup.Execute(runCtx, services.TriggerManual, minAge, policy.Categories)
	if errors.Is(err, services.ErrCleanupInProgress) {
		// Another run (scheduled or manual) holds the guard. Nothing ran and
		// nothing was recorded, so this is a refusal, not a failure
		// (agent-os-yicu).
		handleError(c, models.NewAppError(http.StatusConflict, cleanupInProgressCode, cleanupInProgressMessage))
		return
	}
	if errors.Is(err, services.ErrCleanupTurnBusy) {
		// A stack operation holds the exclusive turn this run needs. Nothing
		// was removed or recorded; the message names the holder, as the other
		// exclusive-turn routes' 409 does.
		handleError(c, models.NewAppError(http.StatusConflict, models.ErrOperationInProgress, err.Error()))
		return
	}
	if err != nil {
		// Execute records a failed run row before returning, so the history is
		// already honest; this only turns the error into a response.
		slog.Error("Docker cleanup run failed", "error", err)
		respondDockerErr(c, err, http.StatusInternalServerError, "INTERNAL_ERROR", "Docker cleanup failed")
		return
	}

	logActionFromContext(h.actionLog, c, nil, services.ActionPrune, gin.H{
		"resource":              "docker_cleanup",
		"images_deleted":        run.ImagesDeleted,
		"space_reclaimed":       run.BytesReclaimed,
		"cache_space_reclaimed": run.CacheBytesReclaimed,
		"containers_deleted":    run.ContainersDeleted,
		"volumes_deleted":       run.VolumesDeleted,
		"networks_deleted":      run.NetworksDeleted,
		"other_space_reclaimed": run.OtherBytesReclaimed,
		"min_age_hours":         run.MinAgeHours,
		"categories":            run.Categories,
	})
	BroadcastEvent(models.StackEvent{Type: "resource_changed", Event: "docker_cleanup", Timestamp: time.Now()})

	c.JSON(http.StatusOK, run)
}

// cleanupMinAgeFromRequest resolves the age floor for a preview or a run: the
// optional body value when present, the stored policy otherwise. It writes the
// error response itself and reports whether the caller may proceed.
//
// An unreadable policy REFUSES rather than falling back to
// DefaultCleanupMinAgeHours. Pruning under a floor nobody chose, on the strength
// of a database fault, is what agent-os-rltu and agent-os-r1kc settled against.
func (h *ResourcesHandler) cleanupMinAgeFromRequest(c *gin.Context) (int, bool) {
	var req struct {
		MinAgeHours *int `json:"minAgeHours"`
	}
	// An absent or empty body is the ordinary case, not an error: ShouldBindJSON
	// returns io.EOF for it. Only a body that is present and malformed is
	// rejected, which is why this discriminates on the error rather than
	// ignoring it — a client that sent `{"minAgeHours":"nope"}` must not be
	// silently served the policy default.
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		handleError(c, models.NewAppError(http.StatusBadRequest, models.ErrValidation, "Invalid request body"))
		return 0, false
	}

	if req.MinAgeHours != nil {
		if !validCleanupMinAge(c, *req.MinAgeHours) {
			return 0, false
		}
		return *req.MinAgeHours, true
	}

	policy, err := services.ResolveDockerCleanupPolicy(h.db)
	if err != nil {
		slog.Error("Failed to read the Docker cleanup policy", "error", err)
		handleError(c, models.NewAppErrorWithCause(http.StatusInternalServerError, "INTERNAL_ERROR",
			"Failed to read the Docker cleanup policy", err))
		return 0, false
	}
	return policy.MinAgeHours, true
}

// validCleanupMinAge answers 400 and returns false for an age floor outside
// [MinCleanupAgeHours, MaxCleanupAgeHours]. The ceiling exists because the
// cutoff arithmetic overflows past it and the floor would then let everything
// through (see MaxCleanupAgeHours); the service clamps too, but an operator
// must not be told a value was stored or applied when it was not.
func validCleanupMinAge(c *gin.Context, hours int) bool {
	if hours < services.MinCleanupAgeHours || hours > services.MaxCleanupAgeHours {
		handleError(c, models.NewAppError(http.StatusBadRequest, models.ErrValidation,
			"minAgeHours must be between "+strconv.Itoa(services.MinCleanupAgeHours)+" and "+strconv.Itoa(services.MaxCleanupAgeHours)))
		return false
	}
	return true
}

// getCleanupHistory serves GET /resources/cleanup/history: recorded runs, newest
// first.
//
// THE LIMIT IS CLAMPED HERE, in the handler, not inside GetDockerCleanupRuns.
// That function puts limit straight into `LIMIT ?` with no validation, and this
// route is its only caller, so a handler clamp closes the defect for the whole
// reachable surface. Clamping inside it would split a convention with its
// sibling GetBackupRuns, which is the same shape and out of scope here.
//
// An unparseable, zero or negative limit keeps the default rather than reaching
// SQLite — see maxCleanupHistoryLimit for the measurement that makes the
// negative case load-bearing. parseQueryParamInt (git.go:327) was not used: it
// returns min on an unparseable value, so parseQueryParamInt(l, 1, 100) would
// serve a one-row page for `limit=nonsense` instead of the documented default.
func (h *ResourcesHandler) getCleanupHistory(c *gin.Context) {
	limit := defaultCleanupHistoryLimit
	// The Atoi error is deliberately not surfaced, and the site carries its own
	// //geterrors:ignore below for that reason (agent-os-qyg7.2 replaced the
	// count baseline that used to record it). The analyzer's subject is a
	// DATABASE or DAEMON fault read as a default; this is a client query
	// parameter, where "limit=nonsense" has no answer to report and the
	// documented default is the honest response. Identical shape, identically
	// dispositioned, at getUpdateHistory (updates.go) and getHistory
	// (backup.go) -- one accepted pattern, not a new kind of site. Line numbers
	// are deliberately not cited: they rotted twice already.
	if l := c.Query("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { //geterrors:ignore client-supplied ?limit: malformed and absent both take the default, and the comment above names the seven sibling sites of this one accepted pattern
			limit = v
		}
	}
	if limit > maxCleanupHistoryLimit {
		limit = maxCleanupHistoryLimit
	}

	runs, err := h.db.GetDockerCleanupRuns(limit)
	if err != nil {
		slog.Error("Failed to read the Docker cleanup history", "error", err)
		handleError(c, models.NewAppErrorWithCause(http.StatusInternalServerError, "INTERNAL_ERROR",
			"Failed to read the Docker cleanup history", err))
		return
	}
	if runs == nil {
		runs = []models.DockerCleanupRun{}
	}
	c.JSON(http.StatusOK, gin.H{"runs": runs, "limit": limit})
}
