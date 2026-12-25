package database

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rvben/werkt/internal/domain"
)

const impossibleDate = "0 8 31 2 *"

type scheduleFixture struct {
	t       *testing.T
	ctx     context.Context
	store   *Store
	dataDir string
}

func newScheduleFixture(t *testing.T) *scheduleFixture {
	t.Helper()
	databaseURL := os.Getenv("WERKT_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("WERKT_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	dataDir := t.TempDir()
	store, err := Open(ctx, databaseURL, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	reset := func() {
		if _, err := store.pool.Exec(context.Background(), `TRUNCATE deployments, audit_events, runs, events, triggers, revisions, automations CASCADE`); err != nil {
			t.Errorf("reset database: %v", err)
		}
	}
	reset()
	t.Cleanup(reset)
	return &scheduleFixture{t: t, ctx: ctx, store: store, dataDir: dataDir}
}

func (f *scheduleFixture) deploy(name, digit string, crons ...string) string {
	f.t.Helper()
	value := domain.Manifest{
		APIVersion: "werkt.dev/v1",
		Kind:       "Automation",
		Metadata:   domain.Metadata{Name: name, Project: "tests"},
		Runtime:    domain.Runtime{Language: "go", Command: []string{"./automation"}},
		Execution:  domain.Execution{Concurrency: "forbid"},
	}
	for index, cron := range crons {
		value.Triggers = append(value.Triggers, domain.Trigger{
			ID: fmt.Sprintf("timer-%d", index), Type: "schedule", Config: map[string]any{"cron": cron, "timezone": "UTC"},
		})
	}
	hash := strings.Repeat(digit, 64)
	revisionID, err := f.store.Deploy(f.ctx, value, hash, testStorageFixture(f.t, f.dataDir, "artifacts", hash), testArtifactProvenance(value, hash))
	if err != nil {
		f.t.Fatal(err)
	}
	return revisionID
}

func (f *scheduleFixture) exec(sql string, arguments ...any) {
	f.t.Helper()
	if _, err := f.store.pool.Exec(f.ctx, sql, arguments...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *scheduleFixture) count(sql string, arguments ...any) int {
	f.t.Helper()
	var count int
	if err := f.store.pool.QueryRow(f.ctx, sql, arguments...).Scan(&count); err != nil {
		f.t.Fatal(err)
	}
	return count
}

func (f *scheduleFixture) runs(automationID string) int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM runs WHERE automation_id = $1`, automationID)
}

func (f *scheduleFixture) scheduled(automationID string) int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM triggers WHERE automation_id = $1 AND next_fire_at IS NOT NULL`, automationID)
}

func (f *scheduleFixture) stops(automationID string) int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM audit_events WHERE automation_id = $1 AND action = 'schedule.stopped' AND actor = 'system:scheduler'`, automationID)
}

func (f *scheduleFixture) tick(now time.Time) {
	f.t.Helper()
	if _, err := f.store.EnqueueDueSchedules(f.ctx, now, 100); err != nil {
		f.t.Fatalf("scheduler round at %s: %v", now, err)
	}
}

func TestADateThatNeverOccursStartsNoRun(t *testing.T) {
	fixture := newScheduleFixture(t)
	fixture.deploy("never", "a", impossibleDate)
	fixture.deploy("minutely", "b", "* * * * *")
	if scheduled, stops := fixture.scheduled("never"), fixture.stops("never"); scheduled != 0 || stops != 1 {
		t.Fatalf("after deployment: scheduled=%d stops=%d, want 0 and 1", scheduled, stops)
	}
	now := time.Now()
	for day := 1; day <= 4; day++ {
		fixture.tick(now.AddDate(0, 0, day))
	}
	if runs := fixture.runs("never"); runs != 0 {
		t.Errorf("a date that never occurs started %d runs", runs)
	}
	if runs := fixture.runs("minutely"); runs != 4 {
		t.Errorf("the good schedule ran %d times in 4 rounds", runs)
	}
}

// A stored row can hold the zero time for a date that never occurs, and that
// is always before now.
func TestAStoredZeroTimeStopsTheScheduleWithoutARun(t *testing.T) {
	fixture := newScheduleFixture(t)
	fixture.deploy("never", "a", impossibleDate)
	fixture.exec(`DELETE FROM audit_events`)
	fixture.exec(`UPDATE triggers SET next_fire_at = $1`, time.Time{})
	if due := fixture.count(`SELECT count(*) FROM triggers WHERE next_fire_at <= now()`); due != 1 {
		t.Fatalf("%d triggers are due before the first round, want 1", due)
	}
	now := time.Now()
	for day := range 3 {
		fixture.tick(now.AddDate(0, 0, day))
	}
	if runs, scheduled, stops := fixture.runs("never"), fixture.scheduled("never"), fixture.stops("never"); runs != 0 || scheduled != 0 || stops != 1 {
		t.Fatalf("runs=%d scheduled=%d stops=%d, want 0, 0, and 1", runs, scheduled, stops)
	}
}

func TestAnUnreadableStoredScheduleLeavesTheOthersRunning(t *testing.T) {
	fixture := newScheduleFixture(t)
	fixture.deploy("broken", "a", "* * * * *")
	fixture.deploy("minutely", "b", "* * * * *")
	fixture.exec(`UPDATE triggers SET config = '{"cron": "0 25 * * *"}' WHERE automation_id = 'broken'`)
	now := time.Now()
	for day := 1; day <= 3; day++ {
		fixture.tick(now.AddDate(0, 0, day))
	}
	if runs := fixture.runs("minutely"); runs != 3 {
		t.Errorf("the good schedule ran %d times in 3 rounds", runs)
	}
	// The time that was already planned still counts, and there is none after it.
	if runs, scheduled, stops := fixture.runs("broken"), fixture.scheduled("broken"), fixture.stops("broken"); runs != 1 || scheduled != 0 || stops != 1 {
		t.Errorf("runs=%d scheduled=%d stops=%d, want 1, 0, and 1", runs, scheduled, stops)
	}
}

// A schedule that fails for another reason than its date stays planned, is
// named in the error of every round, and does not hold up the others.
func TestAFailingScheduleLeavesTheOthersRunning(t *testing.T) {
	for name, breakage := range map[string]string{
		"config that is not an object":       `UPDATE triggers SET config = '[]' WHERE automation_id = 'broken'`,
		"unavailable time zone":              `UPDATE triggers SET config = '{"cron": "* * * * *", "timezone": "Mars/Olympus"}' WHERE automation_id = 'broken'`,
		"more retries than a run can record": `UPDATE revisions SET manifest = jsonb_set(manifest, '{execution,retries}', '9999999999') WHERE automation_id = 'broken'`,
		"unreadable manifest":                `UPDATE revisions SET manifest = '[]' WHERE automation_id = 'broken'`,
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newScheduleFixture(t)
			fixture.deploy("broken", "a", "* * * * *")
			fixture.deploy("minutely", "b", "* * * * *")
			fixture.exec(breakage)
			// The broken schedule is always the first in the round.
			fixture.exec(`UPDATE triggers SET next_fire_at = next_fire_at - interval '1 second' WHERE automation_id = 'broken'`)
			now := time.Now()
			for day := 1; day <= 3; day++ {
				created, err := fixture.store.EnqueueDueSchedules(fixture.ctx, now.AddDate(0, 0, day), 100)
				if created != 1 || err == nil || !strings.Contains(err.Error(), "schedule broken/timer-0: ") {
					t.Errorf("round %d: created=%d err=%v", day, created, err)
				}
			}
			if runs := fixture.runs("minutely"); runs != 3 {
				t.Errorf("the good schedule ran %d times in 3 rounds", runs)
			}
			if runs, scheduled, stops := fixture.runs("broken"), fixture.scheduled("broken"), fixture.stops("broken"); runs != 0 || scheduled != 1 || stops != 0 {
				t.Errorf("runs=%d scheduled=%d stops=%d, want 0, 1, and 0", runs, scheduled, stops)
			}
		})
	}
}

func TestStoppedSchedulesDoNotFillTheRound(t *testing.T) {
	fixture := newScheduleFixture(t)
	impossible := make([]string, 101)
	for index := range impossible {
		impossible[index] = impossibleDate
	}
	fixture.deploy("never", "a", impossible...)
	fixture.exec(`UPDATE triggers SET next_fire_at = $1`, time.Time{})
	fixture.deploy("minutely", "b", "* * * * *")
	later := time.Now().Add(time.Hour)
	fixture.tick(later)
	fixture.tick(later)
	if never, minutely := fixture.runs("never"), fixture.runs("minutely"); never != 0 || minutely != 1 {
		t.Fatalf("runs: never=%d minutely=%d, want 0 and 1", never, minutely)
	}
}

// A time zone can be missing on this host only, so the schedule stays planned
// and the round reports the problem.
func TestAnUnavailableTimeZoneDoesNotStopTheSchedule(t *testing.T) {
	for _, config := range []string{
		`{"cron": "* * * * *", "timezone": "Mars/Olympus"}`,
		`{"cron": "TZ=Mars/Olympus * * * * *"}`,
	} {
		fixture := newScheduleFixture(t)
		fixture.deploy("minutely", "a", "* * * * *")
		fixture.exec(`UPDATE triggers SET config = $1`, config)
		if _, err := fixture.store.EnqueueDueSchedules(fixture.ctx, time.Now().Add(time.Hour), 100); err == nil || !strings.Contains(err.Error(), "Mars/Olympus") {
			t.Errorf("config %s: error = %v", config, err)
		}
		if scheduled, stops := fixture.scheduled("minutely"), fixture.stops("minutely"); scheduled != 1 || stops != 0 {
			t.Errorf("config %s: scheduled=%d stops=%d, want 1 and 0", config, scheduled, stops)
		}
	}
}

func TestResumeAndRollbackKeepTheOtherTriggersOfAStoppedSchedule(t *testing.T) {
	fixture := newScheduleFixture(t)
	first := fixture.deploy("mixed", "a", impossibleDate, "* * * * *")
	for _, enabled := range []bool{false, true} {
		if changed, err := fixture.store.SetAutomationEnabled(fixture.ctx, "mixed", enabled, "agent:operator"); err != nil || !changed {
			t.Fatalf("SetAutomationEnabled(%t) = %t, %v", enabled, changed, err)
		}
	}
	if scheduled := fixture.scheduled("mixed"); scheduled != 1 {
		t.Errorf("%d schedules are planned after resuming, want 1", scheduled)
	}
	fixture.deploy("mixed", "b", "0 8 * * *")
	if changed, err := fixture.store.RollbackAutomation(fixture.ctx, "mixed", first, "agent:operator"); err != nil || !changed {
		t.Fatalf("RollbackAutomation() = %t, %v", changed, err)
	}
	if scheduled := fixture.scheduled("mixed"); scheduled != 1 {
		t.Errorf("%d schedules are planned after the rollback, want 1", scheduled)
	}
	fixture.tick(time.Now().Add(time.Hour))
	if runs := fixture.runs("mixed"); runs != 1 {
		t.Errorf("runs=%d, want 1 from the good schedule", runs)
	}
}
