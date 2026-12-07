package services

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thinkbig1979/capstan/backend/internal/database"
	"github.com/thinkbig1979/capstan/backend/internal/models"

	"github.com/thinkbig1979/capstan/backend/internal/errdefs"
)

// agent-os-fn7x.3 — the cleanup scheduler's behavioural arms.
//
// WHY A FAKE RUNNER AND NOT DockerCleanupService. The property under test is the
// POLICY DECISION, not the prune: does the tick call Execute at all, with which
// floor, and does it refuse when the policy cannot be read. A fake that records
// its calls is the only way to observe "was Execute called zero times", which is
// the entire content of AC1.
//
// WHY THE INTERFACE HAS ONE METHOD (D1). The rejected alternative reached the
// pruner off SchedulerService by type assertion, which compiles but which every
// existing test fake fails — so the tick would silently no-op and the arm below
// would pass whether or not the policy check existed. A one-method interface
// cannot be accidentally unsatisfied, so a passing "disabled does nothing" arm
// means the policy check ran rather than that the seam was missing.

type fn7x3ExecuteCall struct {
	trigger     string
	minAgeHours int
	categories  DockerCleanupCategories
}

type fn7x3FakeCleanupRunner struct {
	mu    sync.Mutex
	calls []fn7x3ExecuteCall
	err   error
}

func (f *fn7x3FakeCleanupRunner) Execute(_ context.Context, trigger string, minAgeHours int, categories DockerCleanupCategories) (*models.DockerCleanupRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fn7x3ExecuteCall{trigger: trigger, minAgeHours: minAgeHours, categories: categories})
	if f.err != nil {
		return nil, f.err
	}
	return &models.DockerCleanupRun{ID: "fn7x3-run", Status: "success", MinAgeHours: minAgeHours}, nil
}

func (f *fn7x3FakeCleanupRunner) recorded() []fn7x3ExecuteCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fn7x3ExecuteCall, len(f.calls))
	copy(out, f.calls)
	return out
}

// fn7x3Scheduler wires a scheduler to the given db and a buffered logger, so a
// test can assert on the log as well as on the calls. The buffer is returned
// rather than the logger: every assertion here is about what was written.
func fn7x3Scheduler(t *testing.T, db *database.DB, runner dockerCleanupRunner) (*DockerCleanupSchedulerService, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return NewDockerCleanupScheduler(runner, db, logger), buf
}

func fn7x3MemoryDB(t *testing.T) *database.DB {
	t.Helper()
	db, err := database.NewWithMigrations(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestDockerCleanupDisabledDoesNothing is the bead's AC1 arm, and it is
// TWO-SIDED IN ONE TEST on purpose.
//
// The disabled half alone is worthless as evidence: a tick that never calls
// Execute for ANY reason — a broken seam, a nil runner, a scheduler that never
// resolves the policy — passes it. Only the enabled half, on the same fake and
// the same code path, shows that Execute is reachable at all, which is what makes
// the zero in the first half mean "the policy check refused" rather than "nothing
// works".
//
// WHICH ARM DIES IF THE POLICY CHECK IS DELETED: the disabled one. Deleting
// `if !policy.Enabled { return }` from runCycle leaves the enabled arm green and
// turns the disabled arm red, which is exactly the discrimination AC1 asks for.
func TestDockerCleanupDisabledDoesNothing(t *testing.T) {
	t.Run("disabled by default performs no prune", func(t *testing.T) {
		db := fn7x3MemoryDB(t)
		runner := &fn7x3FakeCleanupRunner{}
		s, buf := fn7x3Scheduler(t, db, runner)

		// No setting written at all: absence IS the disabled state (FR7).
		_, err := db.GetSetting(SettingDockerCleanupEnabled)
		require.ErrorIs(t, err, errdefs.ErrNotFound,
			"the fixture must start with NO stored policy, or this arm is not testing the default")

		s.runCycle(context.Background())

		require.Empty(t, runner.recorded(),
			"the tick pruned while cleanup was disabled: %+v", runner.recorded())
		// An absent row is not a fault and must not log. Otherwise every fresh
		// install prints an ERROR on every interval.
		require.NotContains(t, buf.String(), "level=ERROR",
			"an ABSENT policy logged an error; only an UNREADABLE one may. log: %s", buf.String())
	})

	t.Run("enabled performs the prune", func(t *testing.T) {
		db := fn7x3MemoryDB(t)
		require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
		runner := &fn7x3FakeCleanupRunner{}
		s, _ := fn7x3Scheduler(t, db, runner)

		s.runCycle(context.Background())

		calls := runner.recorded()
		require.Len(t, calls, 1, "the tick did not prune while cleanup was ENABLED; the disabled arm above proves nothing without this")
		require.Equal(t, TriggerScheduled, calls[0].trigger)
		require.Equal(t, DefaultCleanupMinAgeHours, calls[0].minAgeHours,
			"an enabled policy with no stored floor must run at the 168h default, not at the 1h server floor")
	})

	t.Run("enabled honours a stored floor", func(t *testing.T) {
		db := fn7x3MemoryDB(t)
		require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
		require.NoError(t, db.SetSetting(SettingDockerCleanupMinAgeHours, "3"))
		runner := &fn7x3FakeCleanupRunner{}
		s, _ := fn7x3Scheduler(t, db, runner)

		s.runCycle(context.Background())

		calls := runner.recorded()
		require.Len(t, calls, 1)
		require.Equal(t, 3, calls[0].minAgeHours,
			"the tick ignored the stored age floor and used %d", calls[0].minAgeHours)
	})
}

// TestDockerCleanupUnreadablePolicySkipsAndLogs is the rltu/r1kc arm: a settings
// READ FAULT must not read as "the operator turned it off".
//
// Two-sided on the same fixture: hidden -> refuse and log, restored -> prune and
// stay quiet. Without the restored half, a refusal is equally consistent with a
// scheduler that never prunes and a fixture that broke the whole database.
//
// COVERAGE LIMIT, stated rather than implied. The only settings-fault fixture
// this repo has is TABLE-level (hiddenSettingsDB renames `settings` wholesale)
// and a per-key NULL row is rejected by NOT NULL (see hiddenSettingsDB's own
// docblock, measured under agent-os-l42o). So a fault that hits
// docker_cleanup_min_age_hours WHILE docker_cleanup_enabled still answers true
// cannot be constructed here. ResolveDockerCleanupPolicy reads enabled first and
// returns on the first error, so a real table-wide fault surfaces as the enabled
// fault and the pass is skipped either way — which is the behaviour required. The
// min-age-only variant is NOT separately covered.
func TestDockerCleanupUnreadablePolicySkipsAndLogs(t *testing.T) {
	t.Parallel()
	db, hide, restore := hiddenSettingsDB(t)
	require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"),
		"seed the opt-in this test is about: the fault must not look like a deliberate opt-out")
	runner := &fn7x3FakeCleanupRunner{}
	s, buf := fn7x3Scheduler(t, db, runner)

	hide()
	s.runCycle(context.Background())

	require.Empty(t, runner.recorded(),
		"the tick pruned on the strength of a database fault, under a floor nobody could be read to have chosen")
	log := buf.String()
	require.Contains(t, log, "level=ERROR",
		"an unreadable policy was skipped SILENTLY; the operator who opted in now has cleanup off with no signal, and the only other symptom is the disk filling. log: %s", log)
	require.Contains(t, log, "no such table",
		"the ERROR line does not carry the underlying cause, so the fault is undiagnosable: %s", log)

	restore()
	buf.Reset()
	s.runCycle(context.Background())

	require.Len(t, runner.recorded(), 1,
		"the same scheduler did not prune once the settings table answered again, so the refusal above was not about the fault")
	require.NotContains(t, buf.String(), "level=ERROR",
		"a healthy read still logged an error: %s", buf.String())
}

// TestDockerCleanupStartFromPolicyArmsOnlyWhenEnabled covers the arming decision,
// which is a different question from the tick's: the tick re-reads the policy, so
// disabling takes effect without a restart, but ENABLING needs the ticker armed.
func TestDockerCleanupStartFromPolicyArmsOnlyWhenEnabled(t *testing.T) {
	db := fn7x3MemoryDB(t)
	s, buf := fn7x3Scheduler(t, db, &fn7x3FakeCleanupRunner{})
	t.Cleanup(s.Stop)

	s.StartFromPolicy()
	require.False(t, s.IsRunning(), "the scheduler armed a ticker while cleanup was disabled")
	require.NotContains(t, buf.String(), "level=ERROR", "the disabled default logged an error: %s", buf.String())

	require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
	s.StartFromPolicy()
	require.True(t, s.IsRunning(), "the scheduler did not arm after an operator opted in, so enabling cleanup would need a process restart")

	require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "false"))
	s.StartFromPolicy()
	require.False(t, s.IsRunning(), "the scheduler stayed armed after an operator opted back out")
}

// TestDockerCleanupStartFromPolicyRefusesOnAnUnreadablePolicy: the arming half of
// the rltu/r1kc rule. Arming at a default here would start pruning on a host
// whose opt-in could not be read.
func TestDockerCleanupStartFromPolicyRefusesOnAnUnreadablePolicy(t *testing.T) {
	db, hide, restore := hiddenSettingsDB(t)
	require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
	s, buf := fn7x3Scheduler(t, db, &fn7x3FakeCleanupRunner{})
	t.Cleanup(s.Stop)

	hide()
	s.StartFromPolicy()
	require.False(t, s.IsRunning(), "armed a ticker from a policy that could not be read")
	require.Contains(t, buf.String(), "level=ERROR", "refused silently: %s", buf.String())

	restore()
	buf.Reset()
	s.StartFromPolicy()
	require.True(t, s.IsRunning(),
		"the same scheduler did not arm once settings answered again, so the refusal above was not about the fault")
}

// TestDockerCleanupSchedulerTimerFiresAtTheSetTime proves the TIMER path
// reaches runCycle, and at the stored time. Every other test in this file
// calls runCycle directly, which is deterministic but says nothing about
// whether anything ever calls it — the silent-no-op failure mode D1 exists to
// avoid.
//
// The stored time is 2h17m after the bubble's start: never on the hour, so it
// cannot coincide with DefaultCleanupTime in any zone, and a scheduler that
// ignored the stored time (or armed a day ahead) fires nothing by then.
func TestDockerCleanupSchedulerTimerFiresAtTheSetTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := time.Now().Add(2*time.Hour + 17*time.Minute).Truncate(time.Minute)
		db := fn7x3MemoryDB(t)
		require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
		require.NoError(t, db.SetSetting(SettingDockerCleanupTime, target.Format("15:04")))
		runner := &fn7x3FakeCleanupRunner{}
		s, _ := fn7x3Scheduler(t, db, runner)

		s.StartFromPolicy()
		require.True(t, s.IsRunning())

		// A minute before the set time nothing has fired, which is the arm
		// that would go red if the timer fired at arm time.
		time.Sleep(time.Until(target) - time.Minute)
		synctest.Wait()
		require.Empty(t, runner.recorded(), "cleanup ran before its set time")

		time.Sleep(2 * time.Minute)
		synctest.Wait()
		require.Len(t, runner.recorded(), 1, "the timer never reached runCycle at the set time, so the scheduler is a silent no-op")

		s.Stop()
		require.False(t, s.IsRunning())
	})
}

// TestDockerCleanupSchedulerLifecycle mirrors the backup scheduler's lifecycle
// arms: StartScheduled/Stop leave IsRunning honest and Stop is idempotent.
func TestDockerCleanupSchedulerLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := fn7x3MemoryDB(t)
		s, _ := fn7x3Scheduler(t, db, &fn7x3FakeCleanupRunner{})

		s.StartScheduled(defaultCleanupSchedule)
		require.True(t, s.IsRunning())
		s.Stop()
		require.False(t, s.IsRunning())
		s.Stop() // idempotent: a double Stop must not panic on a closed channel
		require.False(t, s.IsRunning())

		s.StartScheduled(defaultCleanupSchedule)
		require.True(t, s.IsRunning())
		s.Stop()
		require.False(t, s.IsRunning())
	})
}

// TestDockerCleanupTickLogsAFailedRun: a cleanup that fails is logged, not
// swallowed. Two-sided against the success arm so a green here is not just "the
// logger writes something for everything".
func TestDockerCleanupTickLogsAFailedRun(t *testing.T) {
	db := fn7x3MemoryDB(t)
	require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))

	runner := &fn7x3FakeCleanupRunner{err: errors.New("fn7x3-prune-exploded")}
	s, buf := fn7x3Scheduler(t, db, runner)
	s.runCycle(context.Background())
	require.Len(t, runner.recorded(), 1)
	require.Contains(t, buf.String(), "fn7x3-prune-exploded",
		"a failed cleanup cycle did not name its cause: %s", buf.String())

	okRunner := &fn7x3FakeCleanupRunner{}
	okSvc, okBuf := fn7x3Scheduler(t, db, okRunner)
	okSvc.runCycle(context.Background())
	require.NotContains(t, okBuf.String(), "level=ERROR",
		"a successful cycle logged an error: %s", okBuf.String())
	require.Contains(t, okBuf.String(), "Scheduled Docker cleanup completed")
}

// TestResolveDockerCleanupPolicyDefaults: absent rows give the documented
// defaults, and an unparseable stored value is a malformed setting rather than a
// fault — it falls back, it does not refuse. That split is resolveIntSetting's,
// and this pins that cleanup inherits it.
func TestResolveDockerCleanupPolicyDefaults(t *testing.T) {
	db := fn7x3MemoryDB(t)

	p, err := ResolveDockerCleanupPolicy(db)
	require.NoError(t, err)
	require.False(t, p.Enabled, "cleanup must be DISABLED by default (FR7)")
	require.Equal(t, DefaultCleanupMinAgeHours, p.MinAgeHours)
	require.Equal(t, "04:00", p.Time, "a new install cleans up at 04:00 (agent-os-27xld)")
	require.Equal(t, "0,1,2,3,4,5,6", p.Days, "a new install cleans up every day (agent-os-27xld)")

	require.NoError(t, db.SetSetting(SettingDockerCleanupMinAgeHours, "not-a-number"))
	p, err = ResolveDockerCleanupPolicy(db)
	require.NoError(t, err, "an unparseable value is a malformed setting, not a database fault")
	require.Equal(t, DefaultCleanupMinAgeHours, p.MinAgeHours)
}

// TestResolveDockerCleanupPolicyRefusesOnAFault is the resolver's own two-sided
// control, separate from the scheduler's: the error has to originate here for the
// tick's refusal to be about the policy read at all.
func TestResolveDockerCleanupPolicyRefusesOnAFault(t *testing.T) {
	db, hide, restore := hiddenSettingsDB(t)
	require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))

	p, err := ResolveDockerCleanupPolicy(db)
	require.NoError(t, err, "the healthy control did not fire")
	require.True(t, p.Enabled)

	hide()
	_, err = ResolveDockerCleanupPolicy(db)
	require.Error(t, err, "an unreadable settings table resolved to a policy anyway")
	require.False(t, errors.Is(err, errdefs.ErrNotFound),
		"the fault arrived as errdefs.ErrNotFound, the predicate that MUST stay a default; this fixture cannot discriminate the branch under test: %v", err)
	require.True(t, strings.Contains(err.Error(), "no such table"), "unexpected error: %v", err)

	restore()
	_, err = ResolveDockerCleanupPolicy(db)
	require.NoError(t, err)
}

// agent-os-8fw2 — a scheduled cleanup that never reached the runner leaves a
// history row, not only a log line.
//
// The runner writes its own docker_cleanup_runs row on every path (record() is
// Execute's single exit), so the history table can only be missing a row for a
// pass that never got that far: an unreadable policy, or an Execute that
// returned no run. These arms read the table back through the same
// GetDockerCleanupRuns the history handler lists from.

// fn8fw2ErrWithRunRunner returns BOTH a run and an error, the shape the real
// DockerCleanupService.Execute produces when a prune fails: the row is already
// written, so the scheduler must not write a second one.
type fn8fw2ErrWithRunRunner struct{ err error }

func (f *fn8fw2ErrWithRunRunner) Execute(_ context.Context, trigger string, minAgeHours int, _ DockerCleanupCategories) (*models.DockerCleanupRun, error) {
	return &models.DockerCleanupRun{ID: "fn8fw2-run", Trigger: trigger, Status: "failed", MinAgeHours: minAgeHours}, f.err
}

func TestDockerCleanupUnreadablePolicyLeavesAHistoryRow(t *testing.T) {
	db, hide, restore := hiddenSettingsDB(t)
	require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
	runner := &fn7x3FakeCleanupRunner{}
	s, _ := fn7x3Scheduler(t, db, runner)

	hide()
	s.runCycle(context.Background())

	runs, err := db.GetDockerCleanupRuns(10)
	require.NoError(t, err)
	require.Len(t, runs, 1,
		"an unreadable policy skipped the cycle and left no docker_cleanup_runs row, so the history shows nothing for the missed pass")
	require.Equal(t, TriggerScheduled, runs[0].Trigger)
	require.Equal(t, "failed", runs[0].Status)
	require.NotNil(t, runs[0].FinishedAt, "an unstarted cycle is finished the moment it is written")
	require.Equal(t, runs[0].StartedAt, *runs[0].FinishedAt)
	require.Zero(t, runs[0].ImagesDeleted)
	require.Zero(t, runs[0].MinAgeHours,
		"no prune ran, so no age floor was applied; recording the default would show a floor nobody chose")
	require.Contains(t, runs[0].ErrorMessage, "cleanup policy could not be read")
	require.Contains(t, runs[0].ErrorMessage, "no such table",
		"the row does not carry the underlying cause: %s", runs[0].ErrorMessage)
	require.Empty(t, runner.recorded(), "the unreadable-policy pass pruned")

	// Same scheduler, same table, settings readable again: a healthy pass adds
	// no row of its own (the runner owns that), so the row above was about the
	// fault and not something every tick writes.
	restore()
	s.runCycle(context.Background())
	runs, err = db.GetDockerCleanupRuns(10)
	require.NoError(t, err)
	require.Len(t, runs, 1, "a healthy pass wrote a scheduler-side row")
	require.Len(t, runner.recorded(), 1)
}

func TestDockerCleanupDisabledWritesNoHistoryRow(t *testing.T) {
	db := fn7x3MemoryDB(t)
	s, _ := fn7x3Scheduler(t, db, &fn7x3FakeCleanupRunner{})

	s.runCycle(context.Background())

	runs, err := db.GetDockerCleanupRuns(10)
	require.NoError(t, err)
	require.Empty(t, runs, "a deliberately disabled cleanup wrote a history row")
}

func TestDockerCleanupExecuteErrorLeavesExactlyOneRow(t *testing.T) {
	t.Run("no run returned: the scheduler records the pass", func(t *testing.T) {
		db := fn7x3MemoryDB(t)
		require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
		require.NoError(t, db.SetSetting(SettingDockerCleanupMinAgeHours, "48"))
		s, _ := fn7x3Scheduler(t, db, &fn7x3FakeCleanupRunner{err: errors.New("fn8fw2-refused-before-row")})

		s.runCycle(context.Background())

		runs, err := db.GetDockerCleanupRuns(10)
		require.NoError(t, err)
		require.Len(t, runs, 1, "Execute returned an error and no run, and the history shows nothing")
		require.Equal(t, TriggerScheduled, runs[0].Trigger)
		require.Equal(t, "failed", runs[0].Status)
		require.Contains(t, runs[0].ErrorMessage, "fn8fw2-refused-before-row")
		require.Equal(t, 48, runs[0].MinAgeHours,
			"the policy WAS read here, so the row carries the floor the pass would have applied")
	})

	t.Run("run returned with the error: the runner already wrote it, no second row", func(t *testing.T) {
		db := fn7x3MemoryDB(t)
		require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
		s, _ := fn7x3Scheduler(t, db, &fn8fw2ErrWithRunRunner{err: errors.New("fn8fw2-prune-exploded")})

		s.runCycle(context.Background())

		runs, err := db.GetDockerCleanupRuns(10)
		require.NoError(t, err)
		require.Empty(t, runs, "the scheduler wrote a row for a run the runner owns")
	})
}

// agent-os-7yjx — the arm-time twin of agent-os-8fw2. StartFromPolicy refuses to
// arm on an unreadable policy; no tick ever runs after that, so without a row the
// history list (the only place an operator looks for a missed cleanup) shows
// nothing while no cleanup happens. The row must say the scheduler was NOT armed,
// which is a different statement from runCycle's "nothing was pruned this pass".

func TestDockerCleanupStartFromPolicyUnreadablePolicyLeavesAHistoryRow(t *testing.T) {
	db, hide, restore := hiddenSettingsDB(t)
	require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
	s, _ := fn7x3Scheduler(t, db, &fn7x3FakeCleanupRunner{})
	t.Cleanup(s.Stop)

	hide()
	s.StartFromPolicy()

	require.False(t, s.IsRunning(), "armed a ticker from a policy that could not be read")
	runs, err := db.GetDockerCleanupRuns(10)
	require.NoError(t, err)
	require.Len(t, runs, 1,
		"an unreadable policy at arm time left no docker_cleanup_runs row, so the history shows nothing while no cleanup will ever run")
	require.Equal(t, TriggerScheduled, runs[0].Trigger)
	require.Equal(t, "failed", runs[0].Status)
	require.NotNil(t, runs[0].FinishedAt)
	require.Zero(t, runs[0].MinAgeHours, "no policy was read, so no floor was applied")
	require.Contains(t, runs[0].ErrorMessage, "NOT armed",
		"the row must say the scheduler never armed: %s", runs[0].ErrorMessage)
	require.NotContains(t, runs[0].ErrorMessage, "this pass",
		"the row reuses the per-tick wording, which describes a cycle that ran: %s", runs[0].ErrorMessage)
	require.Contains(t, runs[0].ErrorMessage, "no such table",
		"the row does not carry the underlying cause: %s", runs[0].ErrorMessage)

	// Same scheduler, settings readable again: it arms and adds no row, so the row
	// above was about the fault and not something every arm writes.
	restore()
	s.StartFromPolicy()
	require.True(t, s.IsRunning())
	runs, err = db.GetDockerCleanupRuns(10)
	require.NoError(t, err)
	require.Len(t, runs, 1, "a readable policy wrote a row at arm time")
}

func TestDockerCleanupStartFromPolicyReadableWritesNoHistoryRow(t *testing.T) {
	for name, enabled := range map[string]string{"disabled": "false", "enabled": "true"} {
		t.Run(name, func(t *testing.T) {
			db := fn7x3MemoryDB(t)
			require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, enabled))
			s, _ := fn7x3Scheduler(t, db, &fn7x3FakeCleanupRunner{})
			t.Cleanup(s.Stop)

			s.StartFromPolicy()

			runs, err := db.GetDockerCleanupRuns(10)
			require.NoError(t, err)
			require.Empty(t, runs, "arming from a readable %s policy wrote a history row", name)
		})
	}
}

// yicuBlockingRunner holds Execute open until released, so a test can land a
// second tick while the first cycle is still inside Execute.
type yicuBlockingRunner struct {
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	calls   int
}

func (f *yicuBlockingRunner) Execute(_ context.Context, _ string, minAgeHours int, _ DockerCleanupCategories) (*models.DockerCleanupRun, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	f.entered <- struct{}{}
	<-f.release
	return &models.DockerCleanupRun{ID: "yicu-run", Status: "success", MinAgeHours: minAgeHours}, nil
}

// TestDockerCleanupTickSkipsWhileACycleRuns pins the scheduler's own
// single-flight guard (agent-os-yicu): a tick that lands while a cycle is in
// Execute logs and skips, it does not start a second cycle and does not error.
// No test covered this before the service-level guard was added beside it.
func TestDockerCleanupTickSkipsWhileACycleRuns(t *testing.T) {
	db := fn7x3MemoryDB(t)
	require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
	runner := &yicuBlockingRunner{entered: make(chan struct{}, 2), release: make(chan struct{})}
	s, buf := fn7x3Scheduler(t, db, runner)

	require.True(t, s.beginCycle(context.Background()), "the first tick must start a cycle")
	<-runner.entered

	started := s.beginCycle(context.Background())

	close(runner.release)
	s.wg.Wait()

	require.False(t, started, "a tick during a running cycle started a second one")
	runner.mu.Lock()
	calls := runner.calls
	runner.mu.Unlock()
	require.Equal(t, 1, calls, "Execute ran once per started cycle, and only one may start")
	require.Contains(t, buf.String(), "Docker cleanup cycle still running; skipping tick")
	require.NotContains(t, buf.String(), "level=ERROR", "a skipped tick is not a failure: %s", buf.String())
}

// TestDockerCleanupTickSkipsWhenAManualRunHoldsTheGuard: when the service refuses
// because a manual run holds its guard, the tick is a skip. It writes no history
// row (the manual run writes its own) and logs no error (agent-os-yicu).
//
// Two-sided: the same fake with a different error does leave the row, which is
// TestDockerCleanupExecuteErrorLeavesExactlyOneRow's first arm; repeated here so
// the zero below is shown against an instrument that fires.
func TestDockerCleanupTickSkipsWhenAManualRunHoldsTheGuard(t *testing.T) {
	db := fn7x3MemoryDB(t)
	require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
	s, buf := fn7x3Scheduler(t, db, &fn7x3FakeCleanupRunner{err: ErrCleanupInProgress})

	s.runCycle(context.Background())

	runs, err := db.GetDockerCleanupRuns(10)
	require.NoError(t, err)
	require.Empty(t, runs, "a tick refused by the guard wrote a history row for a run that never happened")
	require.Contains(t, buf.String(), "skipping tick")
	require.NotContains(t, buf.String(), "level=ERROR", "a guard refusal is not a failure: %s", buf.String())

	control := fn7x3MemoryDB(t)
	require.NoError(t, control.SetSetting(SettingDockerCleanupEnabled, "true"))
	cs, _ := fn7x3Scheduler(t, control, &fn7x3FakeCleanupRunner{err: errors.New("yicu-other-failure")})
	cs.runCycle(context.Background())
	controlRuns, err := control.GetDockerCleanupRuns(10)
	require.NoError(t, err)
	require.Len(t, controlRuns, 1, "control: any other runner error with no run must still leave a row")
}

// agent-os-8hdg — the category switches and the alert threshold (D98-A, D98-C).

// faultOneSettingDB returns a migrated on-disk database whose settings table
// answers every key normally except `key`, whose read fails inside SQLite.
//
// hiddenSettingsDB cannot test a category read: it hides the whole table, so
// the resolver fails on docker_cleanup_enabled, which it reads first, and a
// resolver that ignored every category read error would pass. Here only the
// named key faults. The table is replaced by a view whose value column runs
// abs(-9223372036854775808) for that key, which SQLite rejects with "integer
// overflow" when the row is read.
func faultOneSettingDB(t *testing.T, key string, seed map[string]string) *database.DB {
	t.Helper()
	dataDir := t.TempDir()
	db, err := database.NewWithMigrations(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	for k, v := range seed {
		require.NoError(t, db.SetSetting(k, v))
	}

	side, err := sql.Open("sqlite", filepath.Join(dataDir, "capstan.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = side.Close() })
	_, err = side.Exec(`ALTER TABLE settings RENAME TO settings_real`)
	require.NoError(t, err)
	// The key is spliced in as a literal because a view's body cannot hold a
	// bound parameter: sqlite3 answers `create view w as select ... :k ...`
	// with "parameters are not allowed in views" (run 2026-10-14). Callers
	// pass the package's own setting-name constants, never input.
	_, err = side.Exec(`CREATE VIEW settings AS SELECT key, CASE WHEN key = '` + key + //nolint:gosec // G202: test fixture; key is a package constant and a view cannot take a bound parameter (see above)
		`' THEN abs(-9223372036854775808) ELSE value END AS value FROM settings_real`)
	require.NoError(t, err)
	return db
}

var cleanupCategoryKeys = []string{
	SettingDockerCleanupDanglingImages,
	SettingDockerCleanupUnusedImages,
	SettingDockerCleanupBuildCache,
	SettingDockerCleanupContainers,
	SettingDockerCleanupVolumes,
	SettingDockerCleanupNetworks,
	SettingDockerCleanupAlertThresholdBytes,
}

// TestResolveDockerCleanupPolicyCategories: no rows give today's behaviour,
// stored rows are honoured, and a fault on any ONE of the seven new keys
// refuses rather than resolving that key to its default.
func TestResolveDockerCleanupPolicyCategories(t *testing.T) {
	t.Parallel()
	t.Run("absent rows give the defaults", func(t *testing.T) {
		p, err := ResolveDockerCleanupPolicy(fn7x3MemoryDB(t))
		require.NoError(t, err)
		assert.Equal(t, DockerCleanupCategories{DanglingImages: true, BuildCache: true}, p.Categories)
		assert.Equal(t, int64(5368709120), p.AlertThresholdBytes)
	})

	t.Run("stored rows are honoured", func(t *testing.T) {
		// Every value is the opposite of its default, so a resolver that
		// ignored the rows fails on each field.
		db := fn7x3MemoryDB(t)
		require.NoError(t, db.SetSettings([]database.SettingValue{
			{Key: SettingDockerCleanupDanglingImages, Value: "false"},
			{Key: SettingDockerCleanupUnusedImages, Value: "true"},
			{Key: SettingDockerCleanupBuildCache, Value: "false"},
			{Key: SettingDockerCleanupContainers, Value: "true"},
			{Key: SettingDockerCleanupVolumes, Value: "true"},
			{Key: SettingDockerCleanupNetworks, Value: "true"},
			{Key: SettingDockerCleanupAlertThresholdBytes, Value: "0"},
		}))
		p, err := ResolveDockerCleanupPolicy(db)
		require.NoError(t, err)
		assert.Equal(t, DockerCleanupCategories{UnusedImages: true, Containers: true, Volumes: true, Networks: true}, p.Categories)
		assert.Equal(t, int64(0), p.AlertThresholdBytes, "0 is a stored value (alert off), not an absent one")
	})

	for _, key := range cleanupCategoryKeys {
		t.Run("unreadable "+key+" refuses", func(t *testing.T) {
			// The faulted key holds a row, so the fault is on a real read and
			// not on an absent row (which must stay the default).
			db := faultOneSettingDB(t, key, map[string]string{key: "true", "unrelated_key": "x"})
			_, err := ResolveDockerCleanupPolicy(db)
			require.Error(t, err, "a fault on %s resolved to a policy anyway", key)
			require.Contains(t, err.Error(), "integer overflow")

			// Positive control on the same fixture shape: faulting a key the
			// resolver never reads leaves it working, so the error above is
			// about this key.
			ok := faultOneSettingDB(t, "unrelated_key", map[string]string{key: "true", "unrelated_key": "x"})
			_, err = ResolveDockerCleanupPolicy(ok)
			require.NoError(t, err)
		})
	}
}

// TestResolveDockerCleanupPolicyUpgradedInstall: an install that had the
// retired interval keeps its on/off state and runs at 04:00 every day, with no
// migration row: Edwin's decision for existing setups (agent-os-27xld). The
// stored time and days, once set, are what the policy carries.
func TestResolveDockerCleanupPolicyUpgradedInstall(t *testing.T) {
	db := fn7x3MemoryDB(t)
	require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
	require.NoError(t, db.SetSetting("docker_cleanup_interval_hours", "6"))

	p, err := ResolveDockerCleanupPolicy(db)
	require.NoError(t, err)
	require.True(t, p.Enabled, "the upgrade must not turn cleanup off")
	sched, err := p.Schedule()
	require.NoError(t, err)
	require.Equal(t, DailySchedule{Hour: 4, Minute: 0, Days: []time.Weekday{0, 1, 2, 3, 4, 5, 6}}, sched)

	require.NoError(t, db.SetSettings([]database.SettingValue{
		{Key: SettingDockerCleanupTime, Value: "23:15"},
		{Key: SettingDockerCleanupDays, Value: "2,4"},
	}))
	p, err = ResolveDockerCleanupPolicy(db)
	require.NoError(t, err)
	sched, err = p.Schedule()
	require.NoError(t, err)
	require.Equal(t, DailySchedule{Hour: 23, Minute: 15, Days: []time.Weekday{time.Tuesday, time.Thursday}}, sched,
		"the stored time and days must be what cleanup runs on")
}

// TestDockerCleanupNextRunAt: zero when not armed, and the armed schedule's
// next instant otherwise.
func TestDockerCleanupNextRunAt(t *testing.T) {
	at := time.Date(2026, 10, 14, 9, 0, 0, 0, time.Local)

	t.Run("disabled is zero", func(t *testing.T) {
		s, _ := fn7x3Scheduler(t, fn7x3MemoryDB(t), &fn7x3FakeCleanupRunner{})
		s.now = func() time.Time { return at }
		s.StartFromPolicy()
		t.Cleanup(s.Stop)
		assert.True(t, s.NextRunAt().IsZero(), "a disabled policy arms nothing, so there is no next run")
	})

	t.Run("enabled is the next set time", func(t *testing.T) {
		db := fn7x3MemoryDB(t)
		require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
		require.NoError(t, db.SetSetting(SettingDockerCleanupDays, "3,5")) // Wednesday, Friday
		s, _ := fn7x3Scheduler(t, db, &fn7x3FakeCleanupRunner{})
		clock := at // Wednesday 09:00
		s.now = func() time.Time { return clock }
		s.StartFromPolicy() // 04:00 by default
		t.Cleanup(s.Stop)

		assert.Equal(t, time.Date(2026, 10, 16, 4, 0, 0, 0, time.Local), s.NextRunAt(),
			"after Wednesday's 04:00 the next run is Friday's")
		clock = time.Date(2026, 10, 14, 3, 59, 0, 0, time.Local)
		assert.Equal(t, time.Date(2026, 10, 14, 4, 0, 0, 0, time.Local), s.NextRunAt(),
			"before Wednesday's 04:00 it is today's")

		s.Stop()
		assert.True(t, s.NextRunAt().IsZero(), "a stopped timer has no next run")
	})

	t.Run("an unparseable stored time runs at the default and says so", func(t *testing.T) {
		db := fn7x3MemoryDB(t)
		require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
		require.NoError(t, db.SetSetting(SettingDockerCleanupTime, "25:99"))
		s, buf := fn7x3Scheduler(t, db, &fn7x3FakeCleanupRunner{})
		s.now = func() time.Time { return at }
		s.StartFromPolicy()
		t.Cleanup(s.Stop)

		require.True(t, s.IsRunning(), "a bad stored time must not silence cleanup")
		assert.Equal(t, time.Date(2026, 10, 15, 4, 0, 0, 0, time.Local), s.NextRunAt())
		assert.Contains(t, buf.String(), "Invalid stored Docker cleanup schedule")
		assert.Contains(t, buf.String(), "level=ERROR")
	})
}

// TestDockerCleanupTickPassesThePolicyCategories: the scheduled run receives
// the stored switches, not the defaults. The stored set is the opposite of the
// default on both executed categories, so a tick passing defaults fails.
func TestDockerCleanupTickPassesThePolicyCategories(t *testing.T) {
	db := fn7x3MemoryDB(t)
	require.NoError(t, db.SetSettings([]database.SettingValue{
		{Key: SettingDockerCleanupEnabled, Value: "true"},
		{Key: SettingDockerCleanupDanglingImages, Value: "false"},
		{Key: SettingDockerCleanupBuildCache, Value: "false"},
		{Key: SettingDockerCleanupVolumes, Value: "true"},
	}))
	runner := &fn7x3FakeCleanupRunner{}
	s, _ := fn7x3Scheduler(t, db, runner)

	s.runCycle(context.Background())

	calls := runner.recorded()
	require.Len(t, calls, 1)
	assert.Equal(t, DockerCleanupCategories{Volumes: true}, calls[0].categories)
}

// TestDockerCleanupCategoriesBusyTurnRecordsOneSkippedRow is AC21 (c): a
// scheduled run that needs the exclusive turn and finds it held records
// exactly one 'skipped' row naming the holder, and removes nothing. The next
// tick, with the turn free, runs.
func TestDockerCleanupCategoriesBusyTurnRecordsOneSkippedRow(t *testing.T) {
	db := fn7x3MemoryDB(t)
	require.NoError(t, db.SetSetting(SettingDockerCleanupEnabled, "true"))
	require.NoError(t, db.SetSetting(SettingDockerCleanupMinAgeHours, "24"))
	require.NoError(t, db.SetSetting(SettingDockerCleanupContainers, "true"))

	pruner := &fn7x2FakeDocker{images: []models.DockerImage{
		{ID: "sha256:old", RepoTags: []string{"<none>:<none>"}, Size: 100, Created: hoursAgo(48)},
	}}
	old := hoursAgo(100)
	host := &lr7xFakeHostSpace{cands: HostCandidates{Containers: []HostCandidateItem{{ID: "c-old", Created: &old}}}}
	lock := NewOperationLock()
	svc := NewDockerCleanupService(pruner, db)
	svc.SetHostSpaceService(host)
	svc.SetOperationLock(lock)
	s, _ := fn7x3Scheduler(t, db, svc)

	held, err := lock.AcquireExclusive(OpKindContainerPrune)
	require.NoError(t, err)
	s.runCycle(context.Background())

	runs, err := db.GetDockerCleanupRuns(10)
	require.NoError(t, err)
	require.Len(t, runs, 1, "a busy turn must leave exactly one history row")
	assert.Equal(t, "skipped", runs[0].Status)
	assert.Equal(t, TriggerScheduled, runs[0].Trigger)
	assert.Contains(t, runs[0].ErrorMessage, "container prune in progress since", "the row names the holder")
	assert.Equal(t, 24, runs[0].MinAgeHours)
	assert.Empty(t, runs[0].Categories, "nothing was attempted")
	assert.Empty(t, pruner.imagePruneOpts, "a skipped run pruned dangling images")
	assert.Empty(t, host.freeReqs, "a skipped run removed items")

	// Positive side: with the turn free the next tick runs and records success.
	lock.ReleaseExclusive(held)
	s.runCycle(context.Background())
	runs, err = db.GetDockerCleanupRuns(10)
	require.NoError(t, err)
	require.Len(t, runs, 2)
	statuses := []string{runs[0].Status, runs[1].Status}
	assert.ElementsMatch(t, []string{"skipped", "success"}, statuses)
	require.Len(t, host.freeReqs, 1)
	assert.Equal(t, []string{"c-old"}, host.freeReqs[0].Containers)
	assert.Equal(t, 1, host.invalidations, "a scheduled run that removed items invalidates the host summary exactly once")
}
