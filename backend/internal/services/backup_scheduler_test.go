package services

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thinkbig1979/capstan/backend/internal/database"
	"github.com/thinkbig1979/capstan/backend/internal/models"
)

// fakeBackupRunner implements backupRunner for tests.
type fakeBackupRunner struct {
	callCount atomic.Int32
	// runFn is called by RunBackup; if nil, returns success immediately.
	runFn func(ctx context.Context, stackIDs []string, dryRun bool, trigger string, out chan<- StreamLine) (*models.BackupRun, error)
}

func (f *fakeBackupRunner) RunBackup(
	ctx context.Context,
	stackIDs []string,
	dryRun bool,
	trigger string,
	out chan<- StreamLine,
) (*models.BackupRun, error) {
	f.callCount.Add(1)
	if f.runFn != nil {
		return f.runFn(ctx, stackIDs, dryRun, trigger, out)
	}
	return &models.BackupRun{ID: "test-run", Status: "success"}, nil
}

// newTestBackupScheduler creates a BackupSchedulerService wired to an
// in-memory DB and the provided runner.
func newTestBackupScheduler(t *testing.T, runner backupRunner) *BackupSchedulerService {
	t.Helper()
	db, err := database.NewWithMigrations(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return NewBackupScheduler(runner, db, nil)
}

// TestBackupScheduler_StartIsRunning verifies that IsRunning returns true
// immediately after StartScheduled and false after Stop.
func TestBackupScheduler_StartIsRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &fakeBackupRunner{}
		svc := newTestBackupScheduler(t, runner)

		svc.StartScheduled(everyDayBackup(2, 0))
		assert.True(t, svc.IsRunning(), "IsRunning should be true after StartScheduled")

		svc.Stop()
		assert.False(t, svc.IsRunning(), "IsRunning should be false after Stop")
	})
}

// TestBackupScheduler_RestartLifecycle verifies StartScheduled → Stop →
// StartScheduled → Stop: a stopped scheduler can be armed again.
func TestBackupScheduler_RestartLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &fakeBackupRunner{}
		svc := newTestBackupScheduler(t, runner)

		svc.StartScheduled(everyDayBackup(2, 0))
		assert.True(t, svc.IsRunning())

		svc.Stop()
		assert.False(t, svc.IsRunning())

		svc.StartScheduled(everyDayBackup(3, 0))
		assert.True(t, svc.IsRunning(), "IsRunning should be true after arming again")

		svc.Stop()
		assert.False(t, svc.IsRunning())
	})
}

// sleepPastFires arms sched and sleeps until half a day after its first fire
// plus extraDays more whole days, so exactly 1+extraDays fires have landed:
// the first, then one a day. Fires are a day apart, so the half-day offset
// keeps the sleep well clear of any fire instant. The synctest bubble starts
// on 2000-01-01, away from any DST transition.
func sleepPastFires(t *testing.T, svc *BackupSchedulerService, sched DailySchedule, extraDays int) {
	t.Helper()
	first, ok := sched.NextAfter(time.Now())
	require.True(t, ok)
	svc.StartScheduled(sched)
	time.Sleep(time.Until(first) + time.Duration(extraDays)*24*time.Hour + 12*time.Hour)
}

// TestBackupScheduler_TickTriggersRunBackup verifies that the timer keeps
// firing once a day: exactly two backups by a day and a half after the first
// fire. Exact, not "at least one": it also catches a timer that fires too
// often (a duplicate arm) or stops after the first fire.
func TestBackupScheduler_TickTriggersRunBackup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &fakeBackupRunner{}
		svc := newTestBackupScheduler(t, runner)

		sleepPastFires(t, svc, everyDayBackup(0, 1), 1)
		assert.Equal(t, int32(2), runner.callCount.Load(),
			"an every-day schedule must have fired exactly twice by a day and a half after its first fire")

		svc.Stop()
	})
}

// TestBackupScheduler_StopWhileIdleIsSafe verifies that stopping a scheduler
// that was never started does not panic.
func TestBackupScheduler_StopWhileIdleIsSafe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &fakeBackupRunner{}
		svc := newTestBackupScheduler(t, runner)

		// Must not panic.
		svc.Stop()
		assert.False(t, svc.IsRunning())
	})
}

// TestBackupScheduler_DoubleStopIsSafe verifies that calling Stop twice does
// not panic or deadlock.
func TestBackupScheduler_DoubleStopIsSafe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &fakeBackupRunner{}
		svc := newTestBackupScheduler(t, runner)

		svc.StartScheduled(everyDayBackup(2, 0))
		svc.Stop()
		svc.Stop() // second Stop must be safe

		assert.False(t, svc.IsRunning())
	})
}

// TestBackupScheduler_BusyGuardSkipsTick verifies that a fire landing while a
// cycle still runs is skipped, not stacked: the single-flight guard driven by
// the real timer goroutine, where TestBackupScheduler_BeginCycleGuards calls
// the guard directly.
//
// The blocking RunBackup ignores its context on purpose. The cycle's own
// timeout (backupCycleTimeout) cancels that context two hours in, and a run
// that honoured it would end long before the next day's fire; one that does
// not keeps the cycle running, which is the state the guard exists for. The
// first fire admits the cycle; the next three, a day apart, land while it is
// still running and each is rejected.
func TestBackupScheduler_BusyGuardSkipsTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		blockUntil := make(chan struct{})
		var concurrent atomic.Int32
		var maxConcurrent atomic.Int32

		runner := &fakeBackupRunner{
			runFn: func(ctx context.Context, stackIDs []string, dryRun bool, trigger string, out chan<- StreamLine) (*models.BackupRun, error) {
				n := concurrent.Add(1)
				defer concurrent.Add(-1)
				for {
					old := maxConcurrent.Load()
					if n <= old || maxConcurrent.CompareAndSwap(old, n) {
						break
					}
				}
				<-blockUntil
				return &models.BackupRun{Status: "success"}, nil
			},
		}

		svc, logs := newLoggingBackupScheduler(t, runner)

		sleepPastFires(t, svc, everyDayBackup(0, 1), 3)

		close(blockUntil)
		svc.Stop()

		assert.Equal(t, int32(1), runner.callCount.Load(), "only the first fire may start a backup")
		assert.Equal(t, int32(1), maxConcurrent.Load(),
			"concurrent cycles must not exceed 1 (single-flight guard)")
		assert.Equal(t, 3, strings.Count(logs.String(), "Backup cycle still running; skipping tick"),
			"exactly 3 fires must have been rejected by the guard while the first cycle was blocked")
	})
}

// TestBackupScheduler_ErrBackupUnavailableIsHandled verifies that the scheduler
// keeps firing when RunBackup returns ErrBackupUnavailable: exactly two calls
// by a day and a half after the first fire.
func TestBackupScheduler_ErrBackupUnavailableIsHandled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var callCount atomic.Int32
		runner := &fakeBackupRunner{
			runFn: func(ctx context.Context, stackIDs []string, dryRun bool, trigger string, out chan<- StreamLine) (*models.BackupRun, error) {
				callCount.Add(1)
				return nil, ErrBackupUnavailable
			},
		}

		svc := newTestBackupScheduler(t, runner)
		sleepPastFires(t, svc, everyDayBackup(0, 1), 1)
		assert.Equal(t, int32(2), callCount.Load(),
			"scheduler must keep firing after ErrBackupUnavailable: exactly 2 fires")

		svc.Stop()
		assert.False(t, svc.IsRunning())
	})
}

// TestBackupScheduler_SatisfiesInterface verifies at compile time that
// *BackupSchedulerService satisfies the BackupScheduler interface declared in
// backup.go.
func TestBackupScheduler_SatisfiesInterface(t *testing.T) {
	var _ BackupScheduler = (*BackupSchedulerService)(nil)
}

// ============================================================
// Scheduled (fixed wall-clock) mode — agent-os-mtbo.3
// ============================================================

// syncBuffer is an io.Writer safe for the slog handler to write to from the
// scheduler goroutine while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newLoggingBackupScheduler is newTestBackupScheduler with a captured logger,
// so a test can observe the goroutine's own lifecycle messages.
func newLoggingBackupScheduler(t *testing.T, runner backupRunner) (*BackupSchedulerService, *syncBuffer) {
	t.Helper()
	db, err := database.NewWithMigrations(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return NewBackupScheduler(runner, db, logger), logs
}

// everyDayBackup is the all-weekdays schedule used by most scheduled-mode tests.
func everyDayBackup(hour, minute int) DailySchedule {
	return DailySchedule{
		Hour:   hour,
		Minute: minute,
		Days: []time.Weekday{
			time.Sunday, time.Monday, time.Tuesday, time.Wednesday,
			time.Thursday, time.Friday, time.Saturday,
		},
	}
}

// TestArmDurationFor covers the wall-clock re-check cap. Both sides matter: a
// far deadline must be capped so a clock step cannot be slept through, and a
// near deadline must NOT be stretched to the cap or the fire would be late.
func TestArmDurationFor(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		next time.Time
		want time.Duration
	}{
		{"seven days ahead is capped", now.AddDate(0, 0, 7), scheduledWakeInterval},
		{"one hour ahead is capped", now.Add(time.Hour), scheduledWakeInterval},
		{"exactly the cap is not capped further", now.Add(scheduledWakeInterval), scheduledWakeInterval},
		{"inside the cap is used verbatim", now.Add(10 * time.Second), 10 * time.Second},
		{"one nanosecond ahead is used verbatim", now.Add(time.Nanosecond), time.Nanosecond},
		{"already due fires immediately", now, 0},
		{"overdue fires immediately, never negative", now.Add(-time.Hour), 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, armDurationFor(tc.next, now))
		})
	}
}

// TestBackupScheduler_ScheduledModeArmsFromScheduleTime verifies that
// StartScheduled arms for the configured time of day rather than for an
// interval from process start.
func TestBackupScheduler_ScheduledModeArmsFromScheduleTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &fakeBackupRunner{}
		svc := newTestBackupScheduler(t, runner)

		before := time.Now()
		svc.StartScheduled(everyDayBackup(2, 0))
		t.Cleanup(svc.Stop)

		assert.True(t, svc.IsRunning(), "IsRunning must be true in scheduled mode")

		next, ok := svc.nextFireAt()
		require.True(t, ok, "scheduled mode must have armed a next fire instant")
		assert.Equal(t, 2, next.Hour(), "must arm for the configured hour")
		assert.Equal(t, 0, next.Minute(), "must arm for the configured minute")
		assert.Equal(t, 0, next.Second(), "must arm on the minute")
		assert.True(t, next.After(before), "next fire must be in the future")
		assert.True(t, next.Sub(before) <= 24*time.Hour+time.Minute,
			"an every-day 02:00 schedule must be at most a day out, got %s", next.Sub(before))

		svc.Stop()
		_, ok = svc.nextFireAt()
		assert.False(t, ok, "Stop must clear the armed instant")
	})
}

// TestBackupScheduler_ScheduledModeArmsFromScheduleDays verifies the weekday
// half: a schedule restricted to a single weekday must land on that weekday.
func TestBackupScheduler_ScheduledModeArmsFromScheduleDays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &fakeBackupRunner{}
		svc := newTestBackupScheduler(t, runner)

		svc.StartScheduled(DailySchedule{Hour: 3, Minute: 30, Days: []time.Weekday{time.Wednesday}})
		t.Cleanup(svc.Stop)

		next, ok := svc.nextFireAt()
		require.True(t, ok)
		assert.Equal(t, time.Wednesday, next.Weekday(), "must arm on the only configured weekday")
		assert.Equal(t, 3, next.Hour())
		assert.Equal(t, 30, next.Minute())
		assert.True(t, next.After(time.Now()))
	})
}

// TestBackupScheduler_ScheduledModeEmptyDaysDoesNotStart is the negative half
// of the arming tests: a schedule that fires on no day must not start at all,
// rather than starting and never firing.
func TestBackupScheduler_ScheduledModeEmptyDaysDoesNotStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &fakeBackupRunner{}
		svc, logs := newLoggingBackupScheduler(t, runner)

		svc.StartScheduled(DailySchedule{Hour: 2, Minute: 0, Days: nil})

		assert.False(t, svc.IsRunning(), "a day-less schedule must not start the scheduler")
		_, ok := svc.nextFireAt()
		assert.False(t, ok, "a day-less schedule must not arm a fire instant")
		assert.Contains(t, logs.String(), "schedule selects no weekdays",
			"the refusal must be logged loudly, not silent")
	})
}

// TestBackupScheduler_ScheduledModeFiresAndRearms drives the real timer
// goroutine: the first fire is injected milliseconds away via startScheduledAt,
// and the re-arm afterwards must come from the schedule itself.
//
// Demonstrates: the same goroutine that fires the injected near-term instant
// also re-arms itself from the configured DailySchedule afterwards, with no
// restart. Both waits here are for the SAME goroutine's own forward progress
// from a cold start (fire, then re-arm) — not a race against an
// already-ticking periodic timer — so synctest.Wait() is the right tool, and
// the exact fire instant (call it out, not "eventually >= 1") is checkable
// directly afterwards.
func TestBackupScheduler_ScheduledModeFiresAndRearms(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &fakeBackupRunner{}
		svc := newTestBackupScheduler(t, runner)

		sched := everyDayBackup(2, 0)
		svc.startScheduledAt(sched, time.Now().Add(50*time.Millisecond))
		t.Cleanup(svc.Stop)

		// The injected fire instant is 50ms out; sleeping past it forces the
		// clock across that boundary (Wait() alone would not, since the timer
		// is already armed — see TestApplyTimer_FiresAndAppliesCachedUpdates).
		time.Sleep(60 * time.Millisecond)
		require.Equal(t, int32(1), runner.callCount.Load(),
			"scheduled mode must run exactly one backup at its injected fire instant")

		// After firing, the goroutine re-arms and settles back into its
		// select durably blocked — that transition needs no further clock
		// advance, so Wait() (not another Sleep) is correct here.
		synctest.Wait()
		next, ok := svc.nextFireAt()
		require.True(t, ok)
		assert.Equal(t, 2, next.Hour(), "after firing, the scheduler must re-arm from the schedule")
		assert.Equal(t, 0, next.Minute())

		svc.Stop()
	})
}

// TestBackupScheduler_ScheduledModeUsesCorrectRunBackupArgs verifies that
// RunBackup is called with nil stackIDs, dryRun=false and the scheduled
// trigger.
func TestBackupScheduler_ScheduledModeUsesCorrectRunBackupArgs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type callArgs struct {
			stackIDs []string
			dryRun   bool
			trigger  string
		}
		calls := make(chan callArgs, 4)

		runner := &fakeBackupRunner{
			runFn: func(ctx context.Context, stackIDs []string, dryRun bool, trigger string, out chan<- StreamLine) (*models.BackupRun, error) {
				calls <- callArgs{stackIDs: stackIDs, dryRun: dryRun, trigger: trigger}
				return &models.BackupRun{ID: "test-run", Status: "success"}, nil
			},
		}
		svc := newTestBackupScheduler(t, runner)

		svc.startScheduledAt(everyDayBackup(2, 0), time.Now().Add(50*time.Millisecond))
		t.Cleanup(svc.Stop)

		var got callArgs
		select {
		case got = <-calls:
		case <-time.After(2 * time.Second):
			t.Fatal("timeout waiting for scheduled RunBackup call")
		}
		svc.Stop()

		assert.Nil(t, got.stackIDs, "scheduled backups cover all enabled policies")
		assert.False(t, got.dryRun)
		assert.Equal(t, TriggerScheduled, got.trigger)
	})
}

// TestBackupScheduler_StopDuringScheduledWaitIsPrompt verifies that Stop does
// not wait out the armed duration, and that the timer goroutine actually exits
// rather than being abandoned.
//
// Demonstrates: Stop() tears the scheduled-mode goroutine down immediately —
// under the fake clock "immediately" is now an exact claim (elapsed is ~0,
// not "well under the generous 2s CI allowance" the original comment implied)
// even though the armed wait was up to 24 real hours. synctest.Wait() is
// correct for observing the exit log: nothing here needs the clock to
// advance, only for the goroutine Stop() already unblocked to finish running
// and log on its way out.
func TestBackupScheduler_StopDuringScheduledWaitIsPrompt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &fakeBackupRunner{}
		svc, logs := newLoggingBackupScheduler(t, runner)

		// 02:00 every day: the armed wait is up to 24 hours of wall clock.
		svc.StartScheduled(everyDayBackup(2, 0))
		require.True(t, svc.IsRunning())

		start := time.Now()
		svc.Stop()
		elapsed := time.Since(start)

		assert.False(t, svc.IsRunning(), "IsRunning must be false after Stop")
		assert.Equal(t, time.Duration(0), elapsed,
			"Stop must return immediately under the fake clock, not wait out the armed duration")

		// The goroutine logs on its way out, which is the observable proof it
		// returned rather than leaking while blocked on the timer.
		synctest.Wait()
		assert.Contains(t, logs.String(), "Backup scheduler stopped",
			"the scheduled-mode goroutine must exit on Stop")

		assert.Zero(t, runner.callCount.Load(), "no backup may run after Stop")
	})
}

// TestBackupScheduler_ScheduledDoubleStopAndRestartAreSafe covers the
// lifecycle transitions: double Stop, re-arm after Stop, re-arm while running.
func TestBackupScheduler_ScheduledDoubleStopAndRestartAreSafe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &fakeBackupRunner{}
		svc := newTestBackupScheduler(t, runner)

		svc.StartScheduled(everyDayBackup(2, 0))
		assert.True(t, svc.IsRunning())
		svc.Stop()
		svc.Stop()
		assert.False(t, svc.IsRunning())

		// Arming again replaces the stopped schedule cleanly, and arming while
		// running replaces the running one.
		svc.StartScheduled(everyDayBackup(1, 0))
		assert.True(t, svc.IsRunning())

		svc.StartScheduled(everyDayBackup(4, 15))
		assert.True(t, svc.IsRunning())
		next, ok := svc.nextFireAt()
		require.True(t, ok, "switching to scheduled mode must arm an instant")
		assert.Equal(t, 4, next.Hour())

		svc.Stop()
		assert.False(t, svc.IsRunning())
	})
}

// TestBackupScheduler_BeginCycleGuards exercises the single guard every timer
// fire funnels through. All three outcomes are
// asserted, because a guard tested only in the case that must fire would pass
// on a build with no guard at all.
//
// Demonstrates: beginCycle's guard state (idle/busy/stopped) — the
// synctest.Wait() below is safe because it is waiting on a goroutine JUST
// spawned by beginCycle to reach its own first block point (on <-release),
// not racing an already-armed periodic timer.
func TestBackupScheduler_BeginCycleGuards(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		runner := &fakeBackupRunner{
			runFn: func(ctx context.Context, stackIDs []string, dryRun bool, trigger string, out chan<- StreamLine) (*models.BackupRun, error) {
				<-release
				return &models.BackupRun{ID: "test-run", Status: "success"}, nil
			},
		}
		svc, logs := newLoggingBackupScheduler(t, runner)

		// Idle: a cycle starts.
		require.True(t, svc.beginCycle(context.Background()), "an idle scheduler must start a cycle")
		synctest.Wait()
		require.Equal(t, int32(1), runner.callCount.Load())

		// Busy: the second fire is skipped, with the shared warning.
		assert.False(t, svc.beginCycle(context.Background()), "a fire during a running cycle must skip")
		assert.Equal(t, int32(1), runner.callCount.Load(), "the skipped fire must not run a backup")
		assert.Contains(t, logs.String(), "Backup cycle still running; skipping tick")

		close(release)
		svc.Stop()

		// Stopped: no new cycle may be started once Stop has committed.
		assert.False(t, svc.beginCycle(context.Background()), "a fire after Stop must not start a cycle")
		assert.Equal(t, int32(1), runner.callCount.Load(), "no backup may run after Stop")
	})
}

// ============================================================
// BackupService.StartScheduler / NextRunAt — agent-os-27xld
//
// Written in ON/OFF pairs on one instrument: a test asserting only that an
// enabled schedule starts would pass just as happily on a build that ignored
// the switch entirely.
// ============================================================

// newSchedulerTestSvc builds a BackupService with a fake scheduler, the
// settings rows given, and a captured logger.
func newSchedulerTestSvc(t *testing.T, rows map[string]string) (*BackupService, *fakeScheduler, *syncBuffer) {
	t.Helper()
	db := newBackupTestDB(t)
	for k, v := range rows {
		require.NoError(t, db.SetSetting(k, v))
	}
	runner := &fakeRunner{}
	svc := buildSvc(t, db, &fakeDocker{}, runner, runner)
	logs := &syncBuffer{}
	svc.logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sched := &fakeScheduler{}
	svc.SetScheduler(sched)
	return svc, sched, logs
}

// TestStartScheduler_OnArmsTheStoredSchedule is the ON half: the switch on
// arms the stored time and days.
func TestStartScheduler_OnArmsTheStoredSchedule(t *testing.T) {
	t.Parallel()

	svc, sched, _ := newSchedulerTestSvc(t, map[string]string{
		"backup_schedule_enabled": "true",
		"backup_schedule_time":    "02:00",
		"backup_schedule_days":    "1,3,5",
	})
	svc.StartScheduler()

	got := sched.lastScheduled()
	require.NotNil(t, got, "scheduled backups switched on MUST start the scheduler")
	assert.Equal(t, 2, got.Hour)
	assert.Equal(t, 0, got.Minute)
	assert.Equal(t, []time.Weekday{time.Monday, time.Wednesday, time.Friday}, got.Days)
	assert.True(t, svc.SchedulerRunning(), "schedulerActive must be true so status reports it")
}

// TestStartScheduler_OffArmsNothing is the OFF half, on the same instrument:
// a stored schedule with the switch off must not run.
func TestStartScheduler_OffArmsNothing(t *testing.T) {
	t.Parallel()

	svc, sched, _ := newSchedulerTestSvc(t, map[string]string{
		"backup_schedule_enabled": "false",
		"backup_schedule_time":    "02:00",
		"backup_schedule_days":    "1,3,5",
	})
	svc.StartScheduler()

	sched.mu.Lock()
	started := sched.started
	sched.mu.Unlock()
	assert.False(t, started, "scheduled backups switched off must not start the scheduler")
	assert.False(t, svc.SchedulerRunning())
	assert.Nil(t, svc.NextRunAt(), "nothing is scheduled, so there is no next run")
}

// TestStartScheduler_FreshInstallArmsNothing: with no setting and no env var
// at all, scheduled backups are off, as they were before (interval 0).
func TestStartScheduler_FreshInstallArmsNothing(t *testing.T) {
	t.Parallel()

	svc, sched, _ := newSchedulerTestSvc(t, nil)
	svc.StartScheduler()

	assert.Nil(t, sched.lastScheduled(), "a fresh install must not schedule backups")
	assert.False(t, svc.SchedulerRunning())
}

// TestStartScheduler_InvalidStoredScheduleFallsBackToDefault covers finding D:
// silence is the worst outcome for a backup feature, so a corrupt schedule row
// must degrade to the default schedule rather than to not running, and say so.
func TestStartScheduler_InvalidStoredScheduleFallsBackToDefault(t *testing.T) {
	t.Parallel()

	for name, rows := range map[string]map[string]string{
		"time": {"backup_schedule_enabled": "true", "backup_schedule_time": "25:99", "backup_schedule_days": "1"},
		"days": {"backup_schedule_enabled": "true", "backup_schedule_time": "05:00", "backup_schedule_days": "9"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			svc, sched, logs := newSchedulerTestSvc(t, rows)
			svc.StartScheduler()

			got := sched.lastScheduled()
			require.NotNil(t, got, "an unparseable schedule must not silence backups")
			assert.Equal(t, defaultBackupSchedule, *got, "it must fall back to 02:00 every day")
			assert.True(t, svc.SchedulerRunning())
			assert.Contains(t, logs.String(), "Invalid stored backup schedule; backing up at the default time instead")
			assert.Contains(t, logs.String(), "level=ERROR")
		})
	}
}

// TestStartScheduler_ValidScheduleLogsNoFallback is the control for the test
// above: the fallback line must not fire on a good schedule.
func TestStartScheduler_ValidScheduleLogsNoFallback(t *testing.T) {
	t.Parallel()

	svc, _, logs := newSchedulerTestSvc(t, map[string]string{"backup_schedule_enabled": "true"})
	svc.StartScheduler()
	assert.NotContains(t, logs.String(), "Invalid stored backup schedule")
}

// TestNextRunAt_ReportsTheStoredSchedule: the next run is the schedule's next
// instant, whatever the last run was.
func TestNextRunAt_ReportsTheStoredSchedule(t *testing.T) {
	t.Parallel()

	svc, _, _ := newSchedulerTestSvc(t, map[string]string{
		"backup_schedule_enabled": "true",
		"backup_schedule_time":    "05:45",
	})
	svc.StartScheduler()

	next := svc.NextRunAt()
	require.NotNil(t, next)
	assert.Equal(t, 5, next.Hour())
	assert.Equal(t, 45, next.Minute())
	assert.True(t, next.After(time.Now()))
}

// TestNextRunAt_NilWhenSwitchedOffWhileActive: a scheduler still marked
// active (the switch was turned off and the re-arm has not landed yet)
// reports no next run rather than one that will not happen.
func TestNextRunAt_NilWhenSwitchedOffWhileActive(t *testing.T) {
	t.Parallel()

	svc, _, _ := newSchedulerTestSvc(t, map[string]string{"backup_schedule_enabled": "false"})
	svc.schedulerActive.Store(true)
	assert.Nil(t, svc.NextRunAt())
}

// TestNextRunAt_InvalidScheduleReportsTheDefault: NextRunAt and the fallback
// StartScheduler arms come from one function, so they report the same
// instant: 02:00, not nothing.
func TestNextRunAt_InvalidScheduleReportsTheDefault(t *testing.T) {
	t.Parallel()

	svc, _, _ := newSchedulerTestSvc(t, map[string]string{
		"backup_schedule_enabled": "true",
		"backup_schedule_days":    "",
		"backup_schedule_time":    "notatime",
	})
	svc.StartScheduler()

	next := svc.NextRunAt()
	require.NotNil(t, next, "the default schedule is running, so it has a next run")
	assert.Equal(t, 2, next.Hour())
	assert.Equal(t, 0, next.Minute())
}
