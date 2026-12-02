package state

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
	"github.com/madebyentropy/tnl/internal/testutil"
)

// this isolates the write operation, not a serving-capacity comparison. each
// case offers 32 reports with the same payload, pool and original deadlines.
// singleton shapes retain their own results rather than being hidden in means.
func TestLoadPublisherObservationWrites(t *testing.T) {
	testutil.RequireTestTier(t, testutil.TestTierDatabaseLoad)
	events := *loadAuditEvents
	if events < 1 || events > 256 {
		t.Fatal("requires 1..256 events per report")
	}
	for _, distinct := range []int{1, 16} {
		t.Run(fmt.Sprintf("runs=%d", distinct), func(t *testing.T) {
			f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
			senders := []servicePublicationFixture{f}
			for i := 1; i < distinct; i++ {
				other := f.sibling(t, fmt.Sprintf("write-%d", i), f.now)
				other.start(t, "write", f.now)
				senders = append(senders, readyPublisherAuditFixture(t, other))
			}
			for _, sender := range senders {
				seed := publisherAuditReport(t, sender, f.now)
				if result, err := f.database.IngestServiceRunObservations(t.Context(), seed.ServiceID, seed.RunID, seed.Token, seed.RunNumber, seed.Batch, seed.ReceivedAt); err != nil || result.Accepted != 1 {
					t.Fatal("initialize privacy keys outside measurements", result, err)
				}
			}
			reader, _ := openAuditAuthorityReader(t, f)
			config := reader.pool.Config()
			if *loadOrdinary {
				config.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
			}
			tracer := &mixedWorkflowTracer{queryDelayTracer: &queryDelayTracer{
				connectionTracer: config.ConnConfig.Tracer.(*auditAuthorityTracer).connectionTracer, delay: *loadDelay,
			}}
			config.ConnConfig.Tracer = tracer
			pool, err := pgxpool.NewWithConfig(t.Context(), config)
			if err != nil {
				t.Fatal(err)
			}
			reader.pool.Close()
			reader.pool = pool
			if err := reader.pool.Ping(t.Context()); err != nil {
				t.Fatal(err)
			}
			for _, width := range []int{1, 16} {
				if width*events > 256 {
					continue
				}
				// alternate order without discarding warmup or failed work.
				for pass := range 4 {
					for _, combined := range []bool{pass%2 != 0, pass%2 == 0} {
						reports := make([]PublisherObservationReport, 32)
						for i := range reports {
							reports[i] = publisherAuditReport(t, senders[i%distinct], f.now)
							first := reports[i].Batch.Events[0]
							reports[i].Batch.Events = make([]serviceaudit.Observation, events)
							for j := range reports[i].Batch.Events {
								event := first
								event.EventID = serviceaudit.NewID()
								reports[i].Batch.Events[j] = event
							}
						}
						stats := new(mixedQueryTrace)
						ctx := context.WithValue(t.Context(), mixedQueryTraceKey{}, stats)
						var before, after runtime.MemStats
						runtime.ReadMemStats(&before)
						var elapsed []time.Duration
						accepted, failed, uncertain := 0, 0, 0
						for start := 0; start < len(reports); start += width {
							group := reports[start : start+width]
							call, cancel := context.WithTimeout(ctx, 5*time.Second)
							for i := range group {
								group[i].Context = call
							}
							at := time.Now()
							if combined {
								results, err := reader.IngestServiceRunObservationReports(call, group, f.now)
								if err != nil {
									failed += len(group)
									var commit *PublisherObservationCommitError
									if errors.As(err, &commit) {
										uncertain += len(group)
									}
									t.Error("combined write failed", err)
								} else {
									for _, result := range results {
										accepted += result.Accepted
									}
								}
							} else {
								for _, report := range group {
									result, err := reader.IngestServiceRunObservations(call, report.ServiceID, report.RunID, report.Token, report.RunNumber, report.Batch, report.ReceivedAt)
									if err != nil {
										failed++
										var commit *PublisherObservationCommitError
										if errors.As(err, &commit) {
											uncertain++
										}
										t.Error("direct write failed", err)
									}
									accepted += result.Accepted
								}
							}
							elapsed = append(elapsed, time.Since(at))
							cancel()
						}
						runtime.ReadMemStats(&after)
						slices.Sort(elapsed)
						expected := 32
						if combined {
							expected /= width
						}
						retried := max(0, stats.acquisitions.Load()-int64(expected))
						t.Logf("runs=%d reports_per_write=%d events_per_report=%d combined=%t pass=%d offered_reports=32 offered_events=%d accepted=%d failed_reports=%d uncertain_reports=%d retried_attempts=%d acquisitions=%d statements=%d exchanges=%d acquire_time=%s held_time=%s samples=%d p50=%s p95=%s max=%s alloc_bytes=%d",
							distinct, width, events, combined, pass, 32*events, accepted, failed, uncertain,
							retried,
							stats.acquisitions.Load(), stats.statements.Load(), stats.exchanges.Load(),
							time.Duration(stats.acquireTime.Load()), time.Duration(stats.heldTime.Load()),
							len(elapsed), elapsed[len(elapsed)/2], elapsed[(len(elapsed)*95+99)/100-1], elapsed[len(elapsed)-1],
							after.TotalAlloc-before.TotalAlloc)
						if accepted != 32*events || failed != 0 {
							t.Error("write comparison lost offered work")
						}
						for i, report := range reports {
							var previous int64
							verifyMixedAuditReport(t, t.Context(), f.database, report.Batch, f.service.TeamID, senders[i%distinct].publisher.ID, &previous)
						}
					}
				}
			}
		})
	}
}
