package state

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
	"github.com/madebyentropy/tnl/internal/testutil"
)

func readyPublisherAuditFixture(t *testing.T, f servicePublicationFixture) servicePublicationFixture {
	t.Helper()
	installPrivateTestCertificate(t, f.database, f.prepared, f.run, f.now)
	f.readyConnections(t, f.now)
	if _, err := f.database.HeartbeatServiceRun(t.Context(), f.service.ID, f.run.RunID, f.run.Token, f.now,
		ServiceRunHealth{Healthy: true, StreamCapacity: 64}); err != nil {
		t.Fatal(err)
	}
	return f
}

func publisherAuditReport(t *testing.T, f servicePublicationFixture, receipt time.Time) PublisherObservationReport {
	t.Helper()
	return PublisherObservationReport{
		Context: t.Context(), ServiceID: f.service.ID, RunID: f.run.RunID, RunNumber: f.run.RunNumber,
		Token: f.run.Token, ReceivedAt: receipt,
		Batch: serviceaudit.Batch{Events: []serviceaudit.Observation{{
			EventID: serviceaudit.NewID(), ServiceID: f.service.ID, ServiceKind: "service",
			RunID: f.run.RunID, RunNumber: f.run.RunNumber, VisitorConnectionID: mustOpaqueID(t, opaqueid.VisitorConnectionPrefix),
			SourceIP: "192.0.2.10", EventType: "http.decision", Outcome: "allowed", OccurredAt: f.now,
		}}},
	}
}

func TestIntegrationPublisherObservationReportsPreserveSendersReceiptsOrderAndDuplicates(t *testing.T) {
	f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
	sibling := f.sibling(t, "other", f.now)
	sibling.start(t, "other", f.now)
	sibling = readyPublisherAuditFixture(t, sibling)
	a := publisherAuditReport(t, f, f.now.Add(time.Second))
	b := publisherAuditReport(t, sibling, f.now.Add(2*time.Second))
	a.Batch.Events = append(a.Batch.Events, a.Batch.Events[0])
	reports := []PublisherObservationReport{a, b, a}
	results, err := f.database.IngestServiceRunObservationReports(t.Context(), reports, f.now.Add(3*time.Second))
	want := []ServiceObservationResult{{Accepted: 1, Duplicates: 1}, {Accepted: 1}, {Duplicates: 2}}
	if err != nil || !slices.Equal(results, want) {
		t.Fatal("combined reports lost input-order counts", results, err)
	}
	var ordered, senders, receipts bool
	err = f.database.pool.QueryRow(t.Context(), `SELECT a.cursor<b.cursor,
		a.publisher_identity_id=$3 AND b.publisher_identity_id=$4,
		a.received_at=$5 AND b.received_at=$6
		FROM control.service_audit_events a,control.service_audit_events b WHERE a.id=$1 AND b.id=$2`,
		a.Batch.Events[0].EventID, b.Batch.Events[0].EventID, f.publisher.ID, sibling.publisher.ID,
		a.ReceivedAt, b.ReceivedAt).Scan(&ordered, &senders, &receipts)
	if err != nil || !ordered || !senders || !receipts {
		t.Fatal("combined reports reordered facts or invented receipt/sender state", ordered, senders, receipts, err)
	}
	results, err = f.database.IngestServiceRunObservationReports(t.Context(), reports, f.now.Add(4*time.Second))
	want = []ServiceObservationResult{{Duplicates: 2}, {Duplicates: 1}, {Duplicates: 2}}
	if err != nil || !slices.Equal(results, want) {
		t.Fatal("replay changed per-report duplicate acknowledgement", results, err)
	}
}

func TestIntegrationPublisherObservationReportsRollbackAllNeighbors(t *testing.T) {
	f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
	original := publisherAuditReport(t, f, f.now)
	if _, err := f.database.IngestServiceRunObservationReports(t.Context(), []PublisherObservationReport{original}, f.now); err != nil {
		t.Fatal(err)
	}
	for _, committed := range []bool{false, true} {
		fresh := publisherAuditReport(t, f, f.now)
		conflict := original
		conflict.Batch.Events = slices.Clone(original.Batch.Events)
		if !committed {
			conflict = fresh
			conflict.Batch.Events = slices.Clone(fresh.Batch.Events)
		}
		conflict.Batch.Events[0].Outcome = "denied"
		results, err := f.database.IngestServiceRunObservationReports(t.Context(), []PublisherObservationReport{fresh, conflict}, f.now)
		if !errors.Is(err, ErrServiceAuditAccess) || results != nil {
			t.Fatal("conflicting report acknowledged fresh neighbors", results, err)
		}
		var count int
		if err := f.database.pool.QueryRow(t.Context(), `SELECT count(*) FROM control.service_audit_events WHERE id=$1`,
			fresh.Batch.Events[0].EventID).Scan(&count); err != nil || count != 0 {
			t.Fatal("combined conflict committed a fresh neighbor", count, err)
		}
	}
}

func TestIntegrationPublisherObservationReportsCancelBeforeCommit(t *testing.T) {
	f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate, err := f.database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if err := controlstatedb.New(gate).LockServiceAuditClock(ctx, controlstatedb.LockServiceAuditClockParams{TeamID: text(f.service.TeamID)}); err != nil {
		t.Fatal(err)
	}
	sender, stopSender := context.WithCancel(t.Context())
	defer stopSender()
	reports := []PublisherObservationReport{publisherAuditReport(t, f, f.now), publisherAuditReport(t, f, f.now)}
	reports[1].Context = sender
	done := make(chan error, 1)
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	workers.Go(func() {
		results, err := f.database.IngestServiceRunObservationReports(ctx, reports, f.now)
		if results != nil {
			done <- errors.New("canceled reports returned counts before commit")
			return
		}
		done <- err
	})
	waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), done)
	stopSender()
	if err := awaitIntegrationResult(t, ctx, done); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled sender did not abort the shared commit", err)
	}
	if err := gate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.database.pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events WHERE id=ANY($1)`,
		[]string{reports[0].Batch.Events[0].EventID, reports[1].Batch.Events[0].EventID}).Scan(&count); err != nil || count != 0 {
		t.Fatal("canceled combined reports committed", count, err)
	}
}

func TestIntegrationPublisherObservationReportsRejectDifferentOwnersAndSenders(t *testing.T) {
	f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
	other := newRestorationOtherTeamPublication(t, f, "separate", f.now)
	other.start(t, "separate", f.now)
	other = readyPublisherAuditFixture(t, other)
	first := publisherAuditReport(t, f, f.now)
	second := publisherAuditReport(t, other, f.now)
	if results, err := f.database.IngestServiceRunObservationReports(t.Context(), []PublisherObservationReport{first, second}, f.now); !errors.Is(err, ErrServiceAuditAccess) || results != nil {
		t.Fatal("caller combined unrelated authority owners", results, err)
	}
	second = first
	second.Token = other.run.Token
	if results, err := f.database.IngestServiceRunObservationReports(t.Context(), []PublisherObservationReport{first, second}, f.now); !errors.Is(err, ErrServiceAccess) || results != nil {
		t.Fatal("a repeated run reused another report's authentication", results, err)
	}
	if result, err := f.database.IngestServiceRunObservations(t.Context(), first.ServiceID, first.RunID, first.Token,
		first.RunNumber, first.Batch, f.now); err != nil || result.Accepted != 1 {
		t.Fatal("rejected combined authority partially committed its first report", result, err)
	}
}

func TestIntegrationPublisherObservationReportsRecheckDeliveryGraceAfterPublicationWait(t *testing.T) {
	f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate, err := f.database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if err := controlstatedb.New(gate).LockServiceAuditClock(ctx, controlstatedb.LockServiceAuditClockParams{TeamID: text(f.service.TeamID)}); err != nil {
		t.Fatal(err)
	}
	var until time.Time
	if err := f.database.pool.QueryRow(ctx, `SELECT publisher_expires_at FROM control.service_runs WHERE id=$1`, f.run.RunID).Scan(&until); err != nil {
		t.Fatal(err)
	}
	reports := []PublisherObservationReport{publisherAuditReport(t, f, f.now), publisherAuditReport(t, f, f.now)}
	now := until.Add(serviceObservationDeliveryGrace - 2*time.Second)
	expired := time.NewTimer(2 * time.Second)
	defer expired.Stop()
	done := make(chan error, 1)
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	workers.Go(func() {
		results, err := f.database.IngestServiceRunObservationReports(ctx, reports, now)
		if results != nil {
			done <- errors.New("expired reports returned committed counts")
			return
		}
		done <- err
	})
	waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), done)
	<-expired.C
	if err := gate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := awaitIntegrationResult(t, ctx, done); !errors.Is(err, ErrServiceAccess) {
		t.Fatal("publication wait extended historical delivery authority", err)
	}
	var count int
	if err := f.database.pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events WHERE id=ANY($1)`,
		[]string{reports[0].Batch.Events[0].EventID, reports[1].Batch.Events[0].EventID}).Scan(&count); err != nil || count != 0 {
		t.Fatal("expired reports survived rollback after publication", count, err)
	}
}

func TestIntegrationPublisherObservationReportsAmortizeAcquisitions(t *testing.T) {
	for _, combined := range []bool{false, true} {
		name := "single"
		if combined {
			name = "combined"
		}
		t.Run(name, func(t *testing.T) {
			f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
			reports := make([]PublisherObservationReport, 16)
			for i := range reports {
				reports[i] = publisherAuditReport(t, f, f.now)
			}
			before := f.database.pool.Stat().AcquireCount()
			if combined {
				results, err := f.database.IngestServiceRunObservationReports(t.Context(), reports, f.now)
				if err != nil || len(results) != len(reports) {
					t.Fatal("combined acquisition comparison failed", err)
				}
				for _, result := range results {
					if result != (ServiceObservationResult{Accepted: 1}) {
						t.Fatal("combined acquisition comparison lost a report", result)
					}
				}
			} else {
				for _, report := range reports {
					result, err := f.database.IngestServiceRunObservations(t.Context(), report.ServiceID, report.RunID, report.Token,
						report.RunNumber, report.Batch, report.ReceivedAt)
					if err != nil || result != (ServiceObservationResult{Accepted: 1}) {
						t.Fatal("single acquisition comparison failed", result, err)
					}
				}
			}
			acquisitions := f.database.pool.Stat().AcquireCount() - before
			want := int64(len(reports))
			if combined {
				want = 1
			}
			if acquisitions != want {
				t.Fatal("combined write did not amortize connection acquisitions", acquisitions, want)
			}
			t.Logf("reports=16 events=16 writer_concurrency=1 combined=%t acquisitions=%d", combined, acquisitions)
		})
	}
}

func TestIntegrationPublisherObservationReportsShareOneServiceAcrossPublishers(t *testing.T) {
	f := newServicePublicationFixture(t)
	metadata := f.service.ServiceMetadata
	metadata.PublisherPool = true
	var err error
	f.service, err = f.database.ConfigureService(t.Context(), f.service.ID, f.actor(t), metadata, nil, ServiceUpdateConditions{}, f.now)
	if err != nil {
		t.Fatal(err)
	}
	f = readyPublisherAuditFixture(t, f)
	enrollment := publisherEnrollment(t, f.database, serviceTestAuthority{TeamID: f.service.TeamID, ActingIdentityID: f.actor(t)},
		PublisherScope{TeamID: f.service.TeamID, Kind: "service", ServiceID: f.service.ID}, f.now)
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other := f
	other.publisher, err = f.database.RedeemPublisherEnrollment(t.Context(), enrollment.Key, public, f.now)
	if err != nil {
		t.Fatal(err)
	}
	other.start(t, "second-publisher", f.now)
	other = readyPublisherAuditFixture(t, other)
	reports := []PublisherObservationReport{publisherAuditReport(t, f, f.now), publisherAuditReport(t, other, f.now)}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	done := make(chan error, 2)
	start := make(chan struct{})
	for _, batch := range [][]PublisherObservationReport{reports, {reports[1], reports[0]}} {
		workers.Go(func() {
			<-start
			results, err := f.database.IngestServiceRunObservationReports(ctx, batch, f.now)
			if err == nil && (len(results) != 2 || results[0].Accepted+results[0].Duplicates != 1 ||
				results[1].Accepted+results[1].Duplicates != 1) {
				err = errors.New("concurrent batch lost a per-publisher acknowledgement")
			}
			done <- err
		})
	}
	close(start)
	for range 2 {
		if err := awaitIntegrationResult(t, ctx, done); err != nil {
			t.Fatal("opposite report order deadlocked or lost publisher authority", err)
		}
	}
	var count int
	if err := f.database.pool.QueryRow(ctx, `SELECT count(DISTINCT publisher_identity_id) FROM control.service_audit_events WHERE id=ANY($1)`,
		[]string{reports[0].Batch.Events[0].EventID, reports[1].Batch.Events[0].EventID}).Scan(&count); err != nil || count != 2 {
		t.Fatal("shared-service reports collapsed different publishers", count, err)
	}
}

func TestIntegrationPublisherObservationReportsAcrossControls(t *testing.T) {
	for _, controls := range []int{1, 2} {
		for _, ordinary := range []bool{false, true} {
			t.Run(fmt.Sprintf("controls=%d/ordinary=%t", controls, ordinary), func(t *testing.T) {
				f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
				other := f.sibling(t, "second", f.now)
				other.start(t, "first", f.now)
				other = readyPublisherAuditFixture(t, other)
				address := f.database.pool.Config().ConnString()
				if *workflowPooler {
					address = testutil.PooledPostgresDatabaseURL(t, address)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				workers := newIntegrationWorkers(t, cancel)
				defer workers.stop()
				reports := []PublisherObservationReport{publisherAuditReport(t, f, f.now), publisherAuditReport(t, other, f.now)}
				type reply struct {
					results []ServiceObservationResult
					err     error
				}
				done := make(chan reply, controls)
				start := make(chan struct{})
				for range controls {
					caller, err := (PoolConfig{URL: address, DisablePreparedStatements: ordinary, WorkPools: testWorkPoolConfig()}).
						Open(ctx, testStorageKey, "", f.database.managedURLMode)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(caller.Close)
					workers.Go(func() {
						select {
						case <-start:
						case <-ctx.Done():
							done <- reply{err: context.Cause(ctx)}
							return
						}
						results, err := caller.IngestServiceRunObservationReports(ctx, reports, f.now)
						done <- reply{results: results, err: err}
					})
				}
				close(start)
				accepted, duplicates := 0, 0
				for range controls {
					select {
					case result := <-done:
						if result.err != nil || len(result.results) != 2 {
							t.Fatal("combined reporting failed across controls or execution modes", result.err)
						}
						for _, counts := range result.results {
							accepted += counts.Accepted
							duplicates += counts.Duplicates
						}
					case <-ctx.Done():
						t.Fatal("combined reports did not settle", context.Cause(ctx))
					}
				}
				if accepted != 2 || duplicates != 2*(controls-1) {
					t.Fatal("separate controls acknowledged the same events as new", accepted, duplicates)
				}
			})
		}
	}
}
