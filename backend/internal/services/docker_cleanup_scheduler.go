package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/thinkbig1979/capstan/backend/internal/database"
	"github.com/thinkbig1979/capstan/backend/internal/models"
)

// Settings keys holding the Docker cleanup policy. Cleanup is GLOBAL -- there
// is no per-stack dangling image -- so it follows the settings-keyed
// backup_auto_prune pattern rather than the per-target auto-update policy
// table.
const (
	SettingDockerCleanupEnabled     = "docker_cleanup_enabled"
	SettingDockerCleanupMinAgeHours = "docker_cleanup_min_age_hours"
	// Automatic cleanup runs at a time of day on chosen weekdays, like
	// scheduled backups (agent-os-27xld). An absent row resolves to
	// DefaultCleanupTime and DefaultScheduleDays, which is also what every
	// install that had the retired docker_cleanup_interval_hours gets: Edwin
	// chose 04:00 every day for them, so no migration writes a row.
	SettingDockerCleanupTime = "docker_cleanup_time"
	SettingDockerCleanupDays = "docker_cleanup_days"

	// One key per category automatic cleanup may remove (D98-A), and the
	// dashboard alert threshold (D98-C). An absent row resolves to the default
	// below, so an install that predates these keys keeps exactly the behaviour
	// it had: dangling images and build cache, nothing else.
	SettingDockerCleanupDanglingImages      = "docker_cleanup_dangling_images"
	SettingDockerCleanupUnusedImages        = "docker_cleanup_unused_images"
	SettingDockerCleanupBuildCache          = "docker_cleanup_build_cache"
	SettingDockerCleanupContainers          = "docker_cleanup_containers"
	SettingDockerCleanupVolumes             = "docker_cleanup_volumes"
	SettingDockerCleanupNetworks            = "docker_cleanup_networks"
	SettingDockerCleanupAlertThresholdBytes = "docker_cleanup_alert_threshold_bytes"
)

// Category names as recorded in docker_cleanup_runs.categories, a
// comma-separated list in this order. Migration 24 backfills
// "dangling_images,build_cache" for every row written before the column
// existed, because that is what every earlier run removed.
const (
	CleanupCategoryDanglingImages = "dangling_images"
	CleanupCategoryUnusedImages   = "unused_images"
	CleanupCategoryBuildCache     = "build_cache"
	CleanupCategoryContainers     = "containers"
	CleanupCategoryVolumes        = "volumes"
	CleanupCategoryNetworks       = "networks"
)

const (
	// DefaultCleanupMinAgeHours is the age floor applied when the setting is
	// unset or unparseable: seven days.
	//
	// This is the DEFAULT, not the floor. MinCleanupAgeHours (docker_cleanup.go)
	// is the floor the API refuses to go below, and it is deliberately much
	// lower -- an operator may legally choose 1h. The spec's deploy-race
	// mitigation ("an image created minutes ago during a deploy or a rollback
	// that nothing references yet") rests on this default, which is what a
	// fresh install gets without choosing anything.
	DefaultCleanupMinAgeHours = 168

	// DefaultCleanupTime is when automatic cleanup runs when no time is
	// stored: 04:00, two hours after the default backup time, on
	// DefaultScheduleDays. Once a day is enough: dangling images accumulate
	// one per auto-update.
	DefaultCleanupTime = "04:00"

	// DockerCleanupRunTimeout bounds one cleanup run, scheduled or manual. A
	// prune of a badly overgrown image store is slow but not hour-slow; the
	// bound exists so a wedged daemon cannot hold the scheduler, or the
	// single-flight guard every run takes, forever (agent-os-yicu).
	DockerCleanupRunTimeout = 30 * time.Minute

	// DefaultCleanupAlertThresholdBytes is the dashboard alert threshold when
	// the setting is unset: 5 GiB (D98-C). 0 turns the alert off.
	DefaultCleanupAlertThresholdBytes int64 = 5 << 30

	// MaxCleanupAlertThresholdBytes is the largest threshold the API accepts:
	// 1 TiB.
	MaxCleanupAlertThresholdBytes int64 = 1 << 40
)

// dockerCleanupRunner is the narrow interface the scheduler needs from
// DockerCleanupService, declared here on the consumer side.
//
// ONE METHOD ON PURPOSE (agent-os-fn7x.3, D1). The alternative considered and
// rejected was hanging the tick off SchedulerService, whose only Docker seam is
// updateChecker: reaching the pruner from there requires a type assertion that
// COMPILES but that every existing test fake fails, so the tick would silently
// no-op and a "disabled does nothing" test would pass whether or not the policy
// check existed. A one-method interface a fake cannot accidentally fail to
// satisfy removes that whole failure mode.
type dockerCleanupRunner interface {
	Execute(ctx context.Context, trigger string, minAgeHours int, categories DockerCleanupCategories) (*models.DockerCleanupRun, error)
}

// DockerCleanupCategories is what automatic cleanup may remove, one switch per
// category (D98-A).
type DockerCleanupCategories struct {
	DanglingImages bool `json:"danglingImages"`
	UnusedImages   bool `json:"unusedImages"`
	BuildCache     bool `json:"buildCache"`
	Containers     bool `json:"containers"`
	Volumes        bool `json:"volumes"`
	Networks       bool `json:"networks"`
}

// DefaultDockerCleanupCategories is the policy an install gets with no category
// rows: what cleanup removed before the categories existed.
func DefaultDockerCleanupCategories() DockerCleanupCategories {
	return DockerCleanupCategories{DanglingImages: true, BuildCache: true}
}

// AnyOn reports whether at least one category is switched on.
func (c DockerCleanupCategories) AnyOn() bool {
	return c.DanglingImages || c.UnusedImages || c.BuildCache || c.Containers || c.Volumes || c.Networks
}

// DockerCleanupPolicy is the operator-facing cleanup policy, resolved from
// settings.
type DockerCleanupPolicy struct {
	Enabled     bool `json:"enabled"`
	MinAgeHours int  `json:"minAgeHours"`
	// Time ("HH:MM") and Days (comma-separated Go weekdays, 0=Sunday) are the
	// stored schedule, in the form ParseDailySchedule takes.
	Time                string                  `json:"time"`
	Days                string                  `json:"days"`
	Categories          DockerCleanupCategories `json:"categories"`
	AlertThresholdBytes int64                   `json:"alertThresholdBytes"`
}

// Schedule is the schedule automatic cleanup runs on: the stored time and
// days, or DefaultCleanupTime on DefaultScheduleDays when they do not parse.
// err is the parse error that forced the default. The PATCH handler rejects a
// bad value with 400, so a stored one was written some other way; cleanup
// still runs, as backups do (effectiveSchedule), and the caller logs why.
func (p DockerCleanupPolicy) Schedule() (DailySchedule, error) {
	sched, err := ParseDailySchedule(p.Time, p.Days)
	if err != nil {
		return defaultCleanupSchedule, err
	}
	return sched, nil
}

// defaultCleanupSchedule is DefaultCleanupTime on DefaultScheduleDays, parsed
// once; see defaultBackupSchedule.
var defaultCleanupSchedule = func() DailySchedule {
	sched, err := ParseDailySchedule(DefaultCleanupTime, DefaultScheduleDays)
	if err != nil {
		panic(fmt.Sprintf("default cleanup schedule does not parse: %v", err))
	}
	return sched
}()

// ResolveDockerCleanupPolicy reads the policy keys, falling back to the
// defaults for an ABSENT or unparseable value and returning an error for an
// UNREADABLE one.
//
// That three-way split is the whole point, and it is why this goes through
// readSetting (backup_config.go) rather than db.GetSetting directly: readSetting
// maps errdefs.ErrNotFound -- and only that -- to the empty string, so an absent row
// is the disabled-by-default state (FR7) while a database that could not answer
// becomes an error the caller must handle. agent-os-rltu and agent-os-r1kc both
// settled that shape as "refuse rather than act at a default when the setting
// cannot be read".
//
// enabled is read FIRST because a settings fault is almost always table-wide, so
// reading it first makes the reported cause the one an operator can act on
// ("could the opt-in be read?") rather than an incidental later key.
func ResolveDockerCleanupPolicy(db *database.DB) (DockerCleanupPolicy, error) {
	enabled, err := resolveBoolSetting(db, SettingDockerCleanupEnabled, "", false)
	if err != nil {
		return DockerCleanupPolicy{}, err
	}
	minAge, err := resolveIntSetting(db, SettingDockerCleanupMinAgeHours, "", DefaultCleanupMinAgeHours)
	if err != nil {
		return DockerCleanupPolicy{}, err
	}
	timeOfDay, err := resolveStringSetting(db, SettingDockerCleanupTime, "", DefaultCleanupTime)
	if err != nil {
		return DockerCleanupPolicy{}, err
	}
	days, err := resolveStringSetting(db, SettingDockerCleanupDays, "", DefaultScheduleDays)
	if err != nil {
		return DockerCleanupPolicy{}, err
	}

	// One call per key, spelled with its constant, so the settings-key
	// classification guard (database/settings_classification_test.go) sees
	// every key this reads. A loop over a table hides them from it.
	defaults := DefaultDockerCleanupCategories()
	var cats DockerCleanupCategories
	if cats.DanglingImages, err = resolveBoolSetting(db, SettingDockerCleanupDanglingImages, "", defaults.DanglingImages); err != nil {
		return DockerCleanupPolicy{}, err
	}
	if cats.UnusedImages, err = resolveBoolSetting(db, SettingDockerCleanupUnusedImages, "", defaults.UnusedImages); err != nil {
		return DockerCleanupPolicy{}, err
	}
	if cats.BuildCache, err = resolveBoolSetting(db, SettingDockerCleanupBuildCache, "", defaults.BuildCache); err != nil {
		return DockerCleanupPolicy{}, err
	}
	if cats.Containers, err = resolveBoolSetting(db, SettingDockerCleanupContainers, "", defaults.Containers); err != nil {
		return DockerCleanupPolicy{}, err
	}
	if cats.Volumes, err = resolveBoolSetting(db, SettingDockerCleanupVolumes, "", defaults.Volumes); err != nil {
		return DockerCleanupPolicy{}, err
	}
	if cats.Networks, err = resolveBoolSetting(db, SettingDockerCleanupNetworks, "", defaults.Networks); err != nil {
		return DockerCleanupPolicy{}, err
	}

	// resolveIntSetting returns a Go int, which is 64 bits on both shipped
	// platforms (linux/amd64, linux/arm64 in docker-publish.yml), so the 1 TiB
	// maximum fits.
	threshold, err := resolveIntSetting(db, SettingDockerCleanupAlertThresholdBytes, "", int(DefaultCleanupAlertThresholdBytes))
	if err != nil {
		return DockerCleanupPolicy{}, err
	}
	return DockerCleanupPolicy{
		Enabled:             enabled,
		MinAgeHours:         minAge,
		Time:                timeOfDay,
		Days:                days,
		Categories:          cats,
		AlertThresholdBytes: int64(threshold),
	}, nil
}

// DockerCleanupSchedulerService runs automatic cleanup at the policy's time of
// day on the policy's weekdays.
//
// It mirrors BackupSchedulerService's lifecycle field-for-field -- same mu,
// done, running single-flight guard, stopped/wg ordering (agent-os-o26) and
// 10-second graceful-shutdown timeout -- and runs the same wait loop,
// dailyTimer (agent-os-27xld).
type DockerCleanupSchedulerService struct {
	runner dockerCleanupRunner
	db     *database.DB
	logger *slog.Logger

	// lifecycleMu serialises StartScheduled, StartFromPolicy, Stop and Close, so
	// StartFromPolicy's stop, policy read and start are one transition and no
	// other lands between them (agent-os-z91e.30, the shape agent-os-z91e.5 gave
	// SchedulerService). Separate from mu on purpose: Stop holds it across its
	// up-to-10s wait for an in-flight cycle, and the tick and cycle goroutines
	// take mu but never lifecycleMu, so that wait cannot deadlock against them.
	// Order: lifecycleMu before mu, never the reverse.
	lifecycleMu sync.Mutex
	// closed is the terminal latch set by Close at process shutdown. Once set,
	// StartScheduled and StartFromPolicy refuse, so a policy PUT still being
	// served during shutdown cannot re-arm the timer. Guarded by lifecycleMu; nothing clears
	// it, it ends with the process.
	closed bool

	mu      sync.Mutex
	timer   *time.Timer // nil while stopped
	done    chan struct{}
	running bool // single-flight guard: true while a cycle is executing
	// stopped is set under mu by Stop() before it ever calls s.wg.Wait(), and
	// checked under the same mu before s.wg.Add(1). Without it, Add from the
	// timer goroutine is unsynchronized with Stop's Wait from the race
	// detector's point of view; see BackupSchedulerService.stopped for the full
	// reasoning (agent-os-o26).
	stopped      bool
	wg           sync.WaitGroup
	parentCtx    context.Context
	parentCancel context.CancelFunc

	// sched is the armed schedule, so NextRunAt can say when it fires next.
	// Set under mu when armed and cleared by stopLocked, so it ends when the
	// timer does. now is the clock NextRunAt reads; tests replace it.
	sched *DailySchedule
	now   func() time.Time
}

// NewDockerCleanupScheduler constructs the scheduler. *DockerCleanupService
// satisfies dockerCleanupRunner, so callers pass it directly.
func NewDockerCleanupScheduler(runner dockerCleanupRunner, db *database.DB, logger *slog.Logger) *DockerCleanupSchedulerService {
	if logger == nil {
		logger = slog.Default()
	}
	//nolint:gosec // stored on the struct as parentCancel; called by Stop(), same lifecycle pattern as BackupSchedulerService
	ctx, cancel := context.WithCancel(context.Background())
	return &DockerCleanupSchedulerService{
		runner:       runner,
		db:           db,
		logger:       logger.With("component", "docker-cleanup-scheduler"),
		parentCtx:    ctx,
		parentCancel: cancel,
		now:          time.Now,
	}
}

// StartScheduled arms the timer for sched. Calling it while running restarts
// it. Production enters through StartFromPolicy.
func (s *DockerCleanupSchedulerService) StartScheduled(sched DailySchedule) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.refuseIfClosed("StartScheduled") {
		return
	}
	s.startLocked(sched)
}

// refuseIfClosed reports whether Close has latched the scheduler shut, logging
// the refused call. The caller holds lifecycleMu.
func (s *DockerCleanupSchedulerService) refuseIfClosed(op string) bool {
	if !s.closed {
		return false
	}
	s.logger.Warn("Docker cleanup scheduler is closed for shutdown; ignoring "+op, "op", op)
	return true
}

// startLocked arms the timer for sched's next slot. The caller holds
// lifecycleMu.
func (s *DockerCleanupSchedulerService) startLocked(sched DailySchedule) {
	next, ok := sched.NextAfter(time.Now())
	if !ok { // arm-refusal-ok: unreachable from production, ParseDailySchedule rejects an empty day list and Schedule falls back to the default
		s.logger.Error("Docker cleanup scheduler not started: schedule selects no weekdays")
		return
	}
	s.startAtLocked(sched, next)
}

// startAtLocked is startLocked with the FIRST fire instant supplied, as
// BackupSchedulerService.startScheduledAt does, so tests can run the real
// timer goroutine within milliseconds. The caller holds lifecycleMu.
func (s *DockerCleanupSchedulerService) startAtLocked(sched DailySchedule, next time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	done, parentCtx := s.resetLocked()

	s.sched = &sched
	// Armed short deliberately; see scheduledWakeInterval.
	s.timer = time.NewTimer(armDurationFor(next, time.Now()))

	s.logger.Info("Docker cleanup scheduler started",
		"time", sched.FormatTime(),
		"days", sched.FormatDays(),
		"next_run", next,
	)
	go dailyTimer{
		name:     "Docker cleanup",
		sched:    sched,
		timer:    s.timer,
		done:     done,
		fire:     func() { s.beginCycle(parentCtx) },
		advanced: func(time.Time) {},
		logger:   s.logger,
	}.run(next)
}

// StartFromPolicy arms the timer from the stored policy, and is the only entry
// point production uses. It is also what the policy PUT handler calls, so an
// operator who opts in does not have to restart the process for the schedule to
// exist.
//
// Three outcomes, not two:
//   - policy unreadable: log at ERROR, arm nothing, and leave a 'failed'
//     docker_cleanup_runs row (agent-os-7yjx). No tick will ever run, so without
//     the row nothing but the log would say cleanup is off. Acting at a default
//     here is the rltu/r1kc shape.
//   - disabled: arm nothing, silently. This is the fresh-install state (FR7) and
//     logging it would print a line on every boot of every install.
//   - enabled: arm at the policy's time and days. A stored schedule that does
//     not parse arms the default (DefaultCleanupTime, every day) and logs at
//     ERROR, as backups do: cleanup quietly stopping is the original incident.
//
// It always stops first (under lifecycleMu, so stop, policy read and start are
// one transition and a concurrent call cannot interleave), so calling it after an operator disables cleanup tears
// the previous timer down rather than leaving it running. That also means the
// policy PUT handler's call, when the read-back fails, has just stopped a timer
// that was armed: the row is written for both callers, because in both the
// outcome is the same (no cleanup runs until the policy is readable).
func (s *DockerCleanupSchedulerService) StartFromPolicy() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.refuseIfClosed("StartFromPolicy") {
		return
	}
	s.stopLocked()

	policy, err := ResolveDockerCleanupPolicy(s.db)
	if err != nil {
		s.logger.Error("Docker cleanup scheduler not started: the cleanup policy could not be read, so it is unknown whether an operator opted in; nothing will be pruned until this is resolved",
			"error", err)
		s.recordUnstartedCycle("failed", 0, fmt.Errorf("the Docker cleanup scheduler was NOT armed: the cleanup policy could not be read, so no cleanup will run until it is readable: %w", err))
		return
	}
	if !policy.Enabled {
		return
	}
	sched, parseErr := policy.Schedule()
	if parseErr != nil { // arm-refusal-ok: not a refusal, the default schedule is armed below; see DockerCleanupPolicy.Schedule
		s.logger.Error("Invalid stored Docker cleanup schedule; cleaning up at the default time instead",
			"time", policy.Time,
			"days", policy.Days,
			"default_time", DefaultCleanupTime,
			"default_days", DefaultScheduleDays,
			"error", parseErr,
		)
	}
	s.startLocked(sched)
}

// resetLocked tears down any previous run and installs a fresh lifecycle. The
// caller holds mu. It returns the new done channel and parent context as locals
// because the goroutine using them must not read the fields Stop() zeroes.
func (s *DockerCleanupSchedulerService) resetLocked() (chan struct{}, context.Context) {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if s.done != nil {
		close(s.done)
	}

	if s.parentCancel != nil {
		s.parentCancel()
	}
	//nolint:gosec // stored on the struct as parentCancel; called by Stop(), or replaced by the next Start() which cancels the old one first, as above
	s.parentCtx, s.parentCancel = context.WithCancel(context.Background())

	s.done = make(chan struct{})
	s.stopped = false

	return s.done, s.parentCtx
}

// beginCycle is the guarded entry to a cleanup cycle. It reports whether a cycle
// was actually started.
func (s *DockerCleanupSchedulerService) beginCycle(parentCtx context.Context) bool {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return false
	}
	if s.running {
		s.mu.Unlock()
		s.logger.Warn("Docker cleanup cycle still running; skipping tick")
		return false
	}
	s.running = true
	// Add while still holding mu: Stop() takes mu to set stopped before it ever
	// calls Wait, so this gives Add and Wait a happens-before edge through the
	// mutex instead of racing (agent-os-o26).
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			s.running = false
			s.mu.Unlock()
		}()
		s.runCycle(parentCtx)
	}()
	return true
}

// Stop stops the timer and waits up to 10 seconds for an in-flight cycle. It
// does not latch: StartScheduled or StartFromPolicy may arm the timer again.
func (s *DockerCleanupSchedulerService) Stop() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.stopLocked()
}

// Close stops the timer like Stop and latches the scheduler shut, so a policy
// PUT that lands after shutdown began cannot re-arm it (agent-os-z91e.30).
// main.go calls it at shutdown; nothing reopens it.
func (s *DockerCleanupSchedulerService) Close() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.closed = true
	s.stopLocked()
}

// stopLocked halts the timer and waits (bounded) for an in-flight cycle. The
// caller holds lifecycleMu.
func (s *DockerCleanupSchedulerService) stopLocked() {
	s.mu.Lock()

	// Commit to shutdown before releasing mu and long before Wait below, so a
	// tick handler that acquires mu after this point skips wg.Add entirely
	// (agent-os-o26).
	s.stopped = true

	if s.timer != nil {
		// Stopped here, drained by the timer goroutine's <-done branch so
		// that timer.C has exactly one receiver.
		s.timer.Stop()
		s.timer = nil
	}
	s.sched = nil
	if s.done != nil {
		select {
		case <-s.done:
		default:
			close(s.done)
		}
		s.done = nil
	}
	if s.parentCancel != nil {
		s.parentCancel()
	}

	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		s.logger.Warn("Timed out waiting for in-flight Docker cleanup cycle during shutdown")
	}
}

// IsRunning reports whether the timer is armed.
func (s *DockerCleanupSchedulerService) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.timer != nil
}

// NextRunAt reports the armed schedule's next instant after now, or the zero
// time when nothing is armed (cleanup disabled, the policy unreadable, or
// stopped).
func (s *DockerCleanupSchedulerService) NextRunAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.timer == nil || s.sched == nil {
		return time.Time{}
	}
	next, ok := s.sched.NextAfter(s.now())
	if !ok {
		return time.Time{}
	}
	return next
}

// runCycle is one tick: re-resolve the policy, then prune only if an operator
// opted in.
//
// The policy is re-read every tick rather than captured at arm time, so
// disabling cleanup takes effect at the next tick without a restart -- the
// direction that matters, because it is the one an operator reaches for when
// something is going wrong.
//
// ON AN UNREADABLE POLICY THIS SKIPS AND LOGS AT ERROR, and the log is not
// optional. Cleanup's disabled state happens to coincide with the safe outcome,
// which INVERTS the usual risk: a read fault reads as "the operator turned it
// off", is indistinguishable from having done so deliberately, and its only
// symptom is the disk filling -- which is spec.md:10-13's original incident
// verbatim ("nothing warned"). Absent rows do NOT reach this branch: readSetting
// maps errdefs.ErrNotFound to the default, so a fresh install logs nothing.
//
// It also never falls back to DefaultCleanupMinAgeHours on a fault. Pruning
// under a floor nobody chose, on the strength of a database fault, is exactly
// what agent-os-rltu and agent-os-r1kc refused.
//
// Both the unreadable-policy skip and an Execute that fails without returning a
// run also leave a 'failed' docker_cleanup_runs row (agent-os-8fw2): the log line
// is not where an operator looks for a missed cleanup, the history list is. A
// run Execute did return is already recorded by Execute's record(), so it is not
// written twice.
func (s *DockerCleanupSchedulerService) runCycle(ctx context.Context) {
	policy, err := ResolveDockerCleanupPolicy(s.db)
	if err != nil {
		s.logger.Error("Docker cleanup skipped: the cleanup policy could not be read, so it is unknown whether an operator opted in and under which age floor; nothing was pruned this pass",
			"error", err)
		s.recordUnstartedCycle("failed", 0, fmt.Errorf("the cleanup policy could not be read, so nothing was pruned this pass: %w", err))
		return
	}
	if !policy.Enabled {
		return
	}

	cycleCtx, cancel := context.WithTimeout(ctx, DockerCleanupRunTimeout)
	defer cancel()

	run, err := s.runner.Execute(cycleCtx, TriggerScheduled, policy.MinAgeHours, policy.Categories)
	if errors.Is(err, ErrCleanupInProgress) {
		// A manual run holds the guard. That run is the cleanup this tick would
		// have done and it records its own row, so this is a skip like the
		// tick-overlap one in beginCycle, not a failure (agent-os-yicu).
		s.logger.Warn("Docker cleanup already running (manual run); skipping tick")
		return
	}
	if errors.Is(err, ErrCleanupTurnBusy) {
		// A stack operation holds the turn this run needs. Nothing was
		// removed; the history says so, and the next tick tries again.
		s.logger.Warn("Docker cleanup skipped: a stack operation holds the turn it needs", "error", err)
		s.recordUnstartedCycle("skipped", policy.MinAgeHours, err)
		return
	}
	if err != nil {
		s.logger.Error("Scheduled Docker cleanup failed", "error", err)
		if run == nil {
			s.recordUnstartedCycle("failed", policy.MinAgeHours, err)
		}
		return
	}
	if run != nil {
		s.logger.Info("Scheduled Docker cleanup completed",
			"run_id", run.ID,
			"status", run.Status,
			"images_deleted", run.ImagesDeleted,
			"bytes_reclaimed", run.BytesReclaimed,
			"cache_bytes_reclaimed", run.CacheBytesReclaimed,
			"containers_deleted", run.ContainersDeleted,
			"volumes_deleted", run.VolumesDeleted,
			"networks_deleted", run.NetworksDeleted,
			"other_bytes_reclaimed", run.OtherBytesReclaimed,
			"min_age_hours", run.MinAgeHours,
		)
	}
}

// recordUnstartedCycle writes a finished docker_cleanup_runs row for a
// scheduled pass that never produced one of its own (agent-os-8fw2), the
// counterpart of BackupSchedulerService.recordUnstartedCycle (agent-os-4i7r).
// status is 'failed', or 'skipped' when the exclusive turn was busy and the
// pass removed nothing by design.
//
// minAgeHours is the floor the pass would have applied, or 0 when the policy
// itself could not be read. 0 is never a floor a real run records, because
// clampCleanupAgeHours lifts every applied floor to MinCleanupAgeHours (1), so
// the history can tell "no floor was applied" from a chosen one. The column is
// NOT NULL, and recording DefaultCleanupMinAgeHours instead would show a floor
// nobody chose.
//
// Best effort: if the write fails too, the database is probably what is broken
// and the log line is all there is.
func (s *DockerCleanupSchedulerService) recordUnstartedCycle(status string, minAgeHours int, cause error) {
	now := time.Now().UTC().Format(time.RFC3339)
	run := &models.DockerCleanupRun{
		ID:           uuid.New().String(),
		Trigger:      TriggerScheduled,
		Status:       status,
		StartedAt:    now,
		FinishedAt:   &now,
		MinAgeHours:  minAgeHours,
		ErrorMessage: fmt.Sprintf("scheduled Docker cleanup did not run: %v", cause),
		// Categories stays empty: nothing was attempted, and the column's
		// default would claim dangling images and build cache were.
	}
	if err := s.db.CreateDockerCleanupRun(run); err != nil {
		s.logger.Error("Could not record the unstarted scheduled Docker cleanup in the history",
			"reason", run.ErrorMessage, "error", err)
	}
}
