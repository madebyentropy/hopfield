package state

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
)

// a report waiting for its final cursor must not exclude current policy reads.
// the combined case takes the distinct-run pipeline, not the singleton shortcut.
func TestIntegrationPublisherAuditAllowsRunObservations(t *testing.T) {
	for _, mode := range []string{"direct", "replay", "combined"} {
		t.Run(mode, func(t *testing.T) {
			f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
			reports := []PublisherObservationReport{publisherAuditReport(t, f, f.now)}
			senders := []servicePublicationFixture{f}
			if mode == "combined" {
				other := f.sibling(t, "shared-audit", f.now)
				other.start(t, "shared-audit", f.now)
				other = readyPublisherAuditFixture(t, other)
				senders = append(senders, other)
				reports = append(reports, publisherAuditReport(t, other, f.now))
			}
			caller, _ := openAuditAuthorityReader(t, f)
			want := []ServiceObservationResult{{Accepted: 1}}
			if mode == "replay" {
				original := reports[0]
				if _, err := caller.IngestServiceRunObservations(t.Context(), original.ServiceID, original.RunID,
					original.Token, original.RunNumber, original.Batch, f.now); err != nil {
					t.Fatal(err)
				}
				neighbor := original.Batch.Events[0]
				neighbor.EventID = serviceaudit.NewID()
				reports[0].Batch.Events = append(slices.Clone(original.Batch.Events), neighbor)
				want[0].Duplicates = 1
			} else if mode == "combined" {
				want = append(want, ServiceObservationResult{Accepted: 1})
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			gate, err := f.database.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			if err := controlstatedb.New(gate).LockServiceAuditClock(ctx,
				controlstatedb.LockServiceAuditClockParams{TeamID: text(f.service.TeamID)}); err != nil {
				t.Fatal(err)
			}
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			done := make(chan error, 1)
			var results []ServiceObservationResult
			workers.Go(func() {
				var err error
				results, err = ingestAuditLockReports(ctx, caller, reports, mode == "combined", f.now)
				done <- err
			})
			auditPID := waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), done)
			for _, sender := range senders {
				read := make(chan error, 1)
				workers.Go(func() {
					read <- caller.AuthorizeConnectorPeerWatch(ctx, sender.service.ID, sender.run.RunID,
						sender.run.RunNumber, sender.run.Token, f.now)
				})
				if blocked := observePublisherVisitorPolicyProgress(t, ctx, f.database, auditPID, read); blocked != "" {
					t.Fatal("audit excluded a read of unchanged run authority", blocked)
				}
			}
			select {
			case err := <-done:
				t.Fatal("audit acknowledged before its final publication", err)
			default:
			}
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := awaitIntegrationResult(t, ctx, done); err != nil || !slices.Equal(results, want) {
				t.Fatal("shared authority lost committed report counts", results, err)
			}
			workers.Wait()
			for _, report := range reports {
				for _, event := range report.Batch.Events {
					var count int
					if err := f.database.pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events
						WHERE id=$1 AND cursor IS NOT NULL`, event.EventID).Scan(&count); err != nil || count != 1 {
						t.Fatal("acknowledged audit lacks its durable cursor", count, err)
					}
				}
			}
		})
	}
}

func TestIntegrationPublisherAuditPreservesRunWriterOrder(t *testing.T) {
	for _, combined := range []bool{false, true} {
		for _, completion := range []string{"commit", "rollback"} {
			t.Run(fmt.Sprintf("combined=%t/%s", combined, completion), func(t *testing.T) {
				f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
				report := publisherAuditReport(t, f, f.now.Add(2*time.Second))
				report.Batch.Events[0].OccurredAt = report.ReceivedAt
				reports := []PublisherObservationReport{report}
				if combined {
					other := f.sibling(t, "writer-order-audit", f.now)
					other.start(t, "writer-order-audit", f.now)
					other = readyPublisherAuditFixture(t, other)
					reports = append(reports, publisherAuditReport(t, other, report.ReceivedAt))
				}
				caller, _ := openAuditAuthorityReader(t, f)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				gate, err := f.database.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackTestTransaction(t, gate)
				if err := lockServiceOwner(ctx, gate, f.service.ID); err != nil {
					t.Fatal(err)
				}
				digest, err := serviceRunCredentialDigest(f.run.RunID, f.run.Token)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := caller.lockPublisherAuditRun(ctx, gate, f.service.ID, f.run.RunID, f.run.RunNumber, digest[:]); err != nil {
					t.Fatal(err)
				}
				// an existing exact-run writer queues behind the active report.
				// a later report must queue behind that writer, even though the
				// active report holds compatible shared authority.
				writer, err := f.database.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackTestTransaction(t, writer)
				workers := newIntegrationWorkers(t, cancel)
				defer workers.stop()
				written := make(chan error, 1)
				workers.Go(func() {
					if err := lockServiceForRun(ctx, writer, f.service.ID); err != nil {
						written <- err
						return
					}
					q := controlstatedb.New(writer)
					run, err := q.LockServiceRun(ctx,
						controlstatedb.LockServiceRunParams{ID: f.run.RunID, ServiceID: f.service.ID})
					if err == nil {
						_, err = closeServiceRun(ctx, q, run, f.now.Add(time.Second))
					}
					if err == nil {
						if completion == "commit" {
							err = writer.Commit(ctx)
						} else {
							err = writer.Rollback(ctx)
						}
					}
					written <- err
				})
				writerPID := waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), written)
				late := make(chan error, 1)
				var results []ServiceObservationResult
				workers.Go(func() {
					var err error
					results, err = ingestAuditLockReports(ctx, caller, reports, combined, report.ReceivedAt)
					late <- err
				})
				waitForPostgresBlock(t, ctx, f.database, writerPID, late)
				if err := gate.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err := awaitIntegrationResult(t, ctx, written); err != nil {
					t.Fatal(err)
				}
				err = awaitIntegrationResult(t, ctx, late)
				want := 0
				if completion == "commit" {
					if !errors.Is(err, ErrServiceAuditAccess) || len(results) != 0 {
						t.Fatal("late report ignored the committed run cutoff", results, err)
					}
				} else {
					want = 1
					expected := make([]ServiceObservationResult, len(reports))
					for i := range expected {
						expected[i].Accepted = 1
					}
					if err != nil || !slices.Equal(results, expected) {
						t.Fatal("rolled-back writer prevented an authorized report", results, err)
					}
				}
				workers.Wait()
				for _, report := range reports {
					var count int
					if err := f.database.pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events WHERE id=$1`,
						report.Batch.Events[0].EventID).Scan(&count); err != nil || count != want {
						t.Fatal("run writer order lost audit atomicity", count, err)
					}
				}
			})
		}
	}
}

// changing the authority lock must not remove the existing same-run report
// serialization. overlapping fresh/replay IDs can arrive in different orders.
func TestIntegrationPublisherAuditSerializesSameRunWrites(t *testing.T) {
	for _, combined := range []bool{false, true} {
		t.Run(fmt.Sprintf("combined=%t", combined), func(t *testing.T) {
			f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
			caller, _ := openAuditAuthorityReader(t, f)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			gate, err := f.database.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			if err := lockServiceOwner(ctx, gate, f.service.ID); err != nil {
				t.Fatal(err)
			}
			digest, err := serviceRunCredentialDigest(f.run.RunID, f.run.Token)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := caller.lockPublisherAuditRun(ctx, gate, f.service.ID, f.run.RunID, f.run.RunNumber, digest[:]); err != nil {
				t.Fatal(err)
			}
			reports := []PublisherObservationReport{publisherAuditReport(t, f, f.now)}
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			done := make(chan error, 1)
			var results []ServiceObservationResult
			workers.Go(func() {
				var err error
				results, err = ingestAuditLockReports(ctx, caller, reports, combined, f.now)
				done <- err
			})
			waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), done)
			if err := gate.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := awaitIntegrationResult(t, ctx, done); err != nil ||
				!slices.Equal(results, []ServiceObservationResult{{Accepted: 1}}) {
				t.Fatal("serialized report lost its commit", results, err)
			}
			workers.Wait()
		})
	}
}

func ingestAuditLockReports(ctx context.Context, database *Database, reports []PublisherObservationReport, combined bool, now time.Time) ([]ServiceObservationResult, error) {
	if combined {
		return database.IngestServiceRunObservationReports(ctx, reports, now)
	}
	report := reports[0]
	result, err := database.IngestServiceRunObservations(ctx, report.ServiceID, report.RunID, report.Token,
		report.RunNumber, report.Batch, now)
	if err != nil {
		if result != (ServiceObservationResult{}) {
			return []ServiceObservationResult{result}, err
		}
		return nil, err
	}
	return []ServiceObservationResult{result}, nil
}
