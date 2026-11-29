package state

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// keep the distinct-service workloads too: one pooled service exercises a
// different lock topology, not a replacement or a maximum-capacity benchmark.
func TestLoadSharedServiceLifecycle(t *testing.T) {
	f := newControlLoadFixtureLayout(t, true)
	if f.routes < 2 {
		t.Fatal("shared-service workload requires at least two publishers")
	}
	sessions := readySteadyLoadSessions(t, f)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	closing := len(sessions) / 2
	for _, phase := range []string{"renew", "close", "revoke"} {
		t.Run(phase, func(t *testing.T) {
			f.startMetrics(t)
			defer f.logStats(t)
			started := time.Now()
			var completed atomic.Int64
			var next atomic.Int64
			start := make(chan struct{})
			errors := make(chan error, 32)
			var workers sync.WaitGroup
			for worker := range 32 {
				workers.Go(func() {
					<-start
					for {
						sequence := int(next.Add(1) - 1)
						if sequence >= len(sessions) {
							return
						}
						// interleave both halves so mutation workers do not all
						// finish before surviving publishers begin renewing.
						index := sequence
						if sequence < closing*2 {
							index = sequence / 2
							if sequence%2 != 0 {
								index += closing
							}
						}
						session := sessions[index]
						d := f.controls[worker%len(f.controls)]
						call, stop := context.WithTimeout(ctx, 10*time.Second)
						var err error
						switch {
						case phase == "close" && index < closing:
							err = d.CloseServiceRun(call, session.service.ID, session.run.RunID, session.run.Token, f.now)
						case phase == "revoke" && index < closing:
							err = d.RevokePublisherIdentity(call, session.service.TeamID, session.publisher.ID, f.actorID, f.now)
						default:
							var run ServiceRunState
							run, err = d.HeartbeatServiceRun(call, session.service.ID, session.run.RunID, session.run.Token, f.now,
								ServiceRunHealth{Healthy: true, StreamCapacity: 64})
							if err == nil && (run.RunID != session.run.RunID || run.RunNumber != session.run.RunNumber || run.State != "ready") {
								err = fmt.Errorf("renewal changed the exact run")
							}
						}
						stop()
						if err != nil {
							errors <- fmt.Errorf("publisher %d: %w", index, err)
							return
						}
						completed.Add(1)
					}
				})
			}
			close(start)
			workers.Wait()
			close(errors)
			for err := range errors {
				t.Error(err)
			}
			if completed.Load() != int64(len(sessions)) {
				t.Fatalf("incomplete %s workload: %d/%d", phase, completed.Load(), len(sessions))
			}
			t.Logf("phase=%s publishers=%d workers=32 elapsed=%s", phase, len(sessions), time.Since(started))
			for index, session := range sessions {
				closed := phase != "renew" && index < closing
				var matches bool
				if err := f.database.pool.QueryRow(ctx, `SELECT service_id=$2 AND run_number=$3 AND
					publisher_identity_id=$4 AND (closed_at IS NOT NULL)=$5
					FROM control.service_runs WHERE id=$1`,
					session.run.RunID, session.service.ID, session.run.RunNumber, session.publisher.ID, closed).Scan(&matches); err != nil || !matches {
					t.Fatal("shared service changed a sibling's durable run", index, err)
				}
				if phase == "revoke" {
					if err := f.database.pool.QueryRow(ctx, `SELECT (revoked_at IS NOT NULL)=$2
						FROM control.publisher_identities WHERE id=$1`, session.publisher.ID, index < closing).Scan(&matches); err != nil || !matches {
						t.Fatal("revocation changed a sibling's identity", index, err)
					}
				}
			}
			expected := len(sessions)
			if phase != "renew" {
				expected -= closing
			}
			assertAssignmentTotals(t, f.database.pool, int64(expected)*2)
		})
		if t.Failed() {
			return
		}
	}
	// recheck every survivor after both mutations, not just a count or success
	// returned before a competing transaction committed.
	for _, session := range sessions[closing:] {
		if err := f.controls[0].AuthorizeConnectorPeerWatch(ctx, session.service.ID, session.run.RunID,
			session.run.RunNumber, session.run.Token, f.now); err != nil {
			t.Fatal("sibling mutation disturbed watch authority", err)
		}
		if err := f.controls[1].CloseServiceRun(ctx, session.service.ID, session.run.RunID, session.run.Token, f.now); err != nil {
			t.Fatal(err)
		}
	}
	assertAssignmentTotals(t, f.database.pool, 0)
}
