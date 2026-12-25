package database_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

// Workers poll at the same moment, so two of them claim while neither claim is
// visible to the other yet.
func TestSimultaneousClaimsNeverOverlapAForbiddenAutomation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 1)
	const workers = 4
	for i := range workers {
		if _, _, err := fixture.store.EnqueueManualRun(ctx, "release-example", fmt.Sprintf("extra-%d", i), "", json.RawMessage(`{}`), "test"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := fixture.admin.Exec(ctx, `UPDATE runs SET concurrency_policy = 'forbid'`); err != nil {
		t.Fatal(err)
	}
	for round := range 25 {
		start := make(chan struct{})
		var claims sync.WaitGroup
		for i := range workers {
			claims.Go(func() {
				<-start
				if _, err := fixture.store.AcquireRun(ctx, fmt.Sprintf("worker-%d", i), time.Minute); err != nil {
					t.Error(err)
				}
			})
		}
		close(start)
		claims.Wait()
		var running int
		if err := fixture.admin.QueryRow(ctx, `SELECT count(*) FROM runs WHERE status = 'running'`).Scan(&running); err != nil {
			t.Fatal(err)
		}
		if running != 1 {
			t.Fatalf("round %d: %d runs of an automation that forbids overlap are running", round, running)
		}
		if _, err := fixture.admin.Exec(ctx, `UPDATE runs SET status = 'queued', lease_owner = NULL, lease_expires_at = NULL`); err != nil {
			t.Fatal(err)
		}
	}
}
