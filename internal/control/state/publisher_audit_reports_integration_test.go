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

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/security/credentials"
	"github.com/madebyentropy/tnl/internal/testutil"
)

func publisherAuditReport(t *testing.T, f servicePublicationFixture, receipt time.Time) PublisherObservationReport {
	t.Helper()
	return PublisherObservationReport{
		Context: t.Context(), ServiceID: f.service.ID, RunID: f.run.RunID, RunNumber: f.run.RunNumber,
		Token: f.run.Token, ReceivedAt: receipt,
		Batch: publisherAuditFixtureBatch(t, f),
	}
}

func TestIntegrationPublisherObservationReportsPreserveSendersReceiptsOrderAndDuplicates(t *testing.T) {
	first := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
	second := first.sibling(t, "second-report", first.now)
	second.start(t, "second-report", first.now)
	second = readyPublisherAuditFixture(t, second)
	// neither service-ID order nor receipt order may replace report order.
	if first.service.ID < second.service.ID {
		first, second = second, first
	}
	a := publisherAuditReport(t, first, first.now.Add(2*time.Second))
	b := publisherAuditReport(t, second, first.now.Add(time.Second))
	a.Batch.Events = append(a.Batch.Events, a.Batch.Events[0])
	repeated := a
	repeated.ReceivedAt = first.now.Add(3 * time.Second)
	reports := []PublisherObservationReport{a, b, repeated}
	for pass := range 2 {
		results, err := first.database.IngestServiceRunObservationReports(t.Context(), reports, first.now.Add(4*time.Second))
		want := []ServiceObservationResult{{Accepted: 1, Duplicates: 1}, {Accepted: 1}, {Duplicates: 2}}
		if pass == 1 {
			want = []ServiceObservationResult{{Duplicates: 2}, {Duplicates: 1}, {Duplicates: 2}}
		}
		if err != nil || !slices.Equal(results, want) {
			t.Fatal("combined reports lost input-order fresh/replay counts", results, err)
		}
	}
	var ordered, senders, receipts bool
	err := first.database.pool.QueryRow(t.Context(), `SELECT a.cursor<b.cursor,
		a.publisher_identity_id=$3 AND b.publisher_identity_id=$4,a.received_at=$5 AND b.received_at=$6
		FROM control.service_audit_events a,control.service_audit_events b WHERE a.id=$1 AND b.id=$2`,
		a.Batch.Events[0].EventID, b.Batch.Events[0].EventID, first.publisher.ID, second.publisher.ID,
		a.ReceivedAt, b.ReceivedAt).Scan(&ordered, &senders, &receipts)
	if err != nil || !ordered || !senders || !receipts {
		t.Fatal("combined reports reordered facts or replaced receipts/senders", ordered, senders, receipts, err)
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
		if !committed {
			conflict = fresh
		}
		conflict.Batch.Events = slices.Clone(conflict.Batch.Events)
		conflict.Batch.Events[0].Outcome = "denied"
		results, err := f.database.IngestServiceRunObservationReports(t.Context(), []PublisherObservationReport{fresh, conflict}, f.now)
		if !errors.Is(err, ErrServiceAuditAccess) || results != nil {
			t.Fatal("conflicting report acknowledged fresh neighbors", results, err)
		}
		assertPublisherReportAbsent(t, f, fresh)
	}
}

func assertPublisherReportAbsent(t *testing.T, f servicePublicationFixture, reports ...PublisherObservationReport) {
	t.Helper()
	var ids []string
	for _, report := range reports {
		for _, event := range report.Batch.Events {
			ids = append(ids, event.EventID)
		}
	}
	var count int
	if err := f.database.pool.QueryRow(t.Context(), `SELECT count(*) FROM control.service_audit_events WHERE id=ANY($1)`, ids).Scan(&count); err != nil || count != 0 {
		t.Fatal("rejected reports committed events", count, err)
	}
}

func TestIntegrationPublisherObservationReportsRejectDifferentOwnersAndSenders(t *testing.T) {
	f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
	other := newRestorationOtherTeamPublication(t, f, "separate", f.now)
	other.start(t, "separate", f.now)
	other = readyPublisherAuditFixture(t, other)
	first, second := publisherAuditReport(t, f, f.now), publisherAuditReport(t, other, f.now)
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

func TestIntegrationPublisherObservationReportsRecheckWaits(t *testing.T) {
	for _, wait := range []string{"changed_token", "canceled_sender", "publication_expiry", "authority_expiry"} {
		t.Run(wait, func(t *testing.T) {
			f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
			other := f.sibling(t, "waited-report", f.now)
			other.start(t, "waited-report", f.now)
			other = readyPublisherAuditFixture(t, other)
			reader, tracer := openAuditAuthorityReader(t, f)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			sender, stopSender := context.WithCancel(ctx)
			defer stopSender()
			reports := []PublisherObservationReport{publisherAuditReport(t, other, f.now), publisherAuditReport(t, f, f.now)}
			reports[0].Context = sender
			gate, err := f.database.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			if wait == "publication_expiry" || wait == "canceled_sender" {
				err = holdAuditWrites(ctx, gate, auditWriteOwner{TeamID: text(f.service.TeamID)})
			} else {
				if err = lockServiceOwner(ctx, gate, f.service.ID); err == nil {
					_, err = controlstatedb.New(gate).LockServiceRun(ctx, controlstatedb.LockServiceRunParams{ID: f.run.RunID, ServiceID: f.service.ID})
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			now := f.now
			if wait == "publication_expiry" || wait == "authority_expiry" {
				var until time.Time
				if err := gate.QueryRow(ctx, `SELECT publisher_expires_at FROM control.service_runs WHERE id=$1`, f.run.RunID).Scan(&until); err != nil {
					t.Fatal(err)
				}
				now = until.Add(serviceObservationDeliveryGrace - time.Second)
			}
			done := make(chan error, 1)
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			workers.Go(func() {
				results, err := reader.IngestServiceRunObservationReports(ctx, reports, now)
				if results != nil {
					err = errors.New("blocked report returned committed counts")
				}
				done <- err
			})
			waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), done)
			if (wait == "changed_token" || wait == "authority_expiry") && tracer.reads.Load() != 0 {
				t.Fatal("authority was read before every lock wait finished")
			}
			switch wait {
			case "changed_token":
				_, digest, err := credentials.NewServiceRunToken()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := gate.Exec(ctx, `UPDATE control.service_runs SET run_token_digest=$2 WHERE id=$1`, f.run.RunID, digest[:]); err != nil {
					t.Fatal(err)
				}
			case "canceled_sender":
				stopSender()
				if err := awaitIntegrationResult(t, ctx, done); !errors.Is(err, context.Canceled) {
					t.Fatal("canceled sender did not abort shared commit", err)
				}
			default:
				// start the deadline-crossing timer only after the blocked
				// transaction is observable, not before its goroutine starts.
				timer := time.NewTimer(time.Second)
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-ctx.Done():
					t.Fatal(context.Cause(ctx))
				}
			}
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if wait != "canceled_sender" {
				if err := awaitIntegrationResult(t, ctx, done); !errors.Is(err, ErrServiceAccess) {
					t.Fatal("wait extended authority or reused a pre-wait credential", err)
				}
			}
			assertPublisherReportAbsent(t, f, reports...)
			assertAuditAuthorityIdle(t, reader)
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
	done, start := make(chan error, 2), make(chan struct{})
	for _, batch := range [][]PublisherObservationReport{reports, {reports[1], reports[0]}} {
		workers.Go(func() {
			<-start
			results, err := f.database.IngestServiceRunObservationReports(ctx, batch, f.now)
			if err == nil && (len(results) != 2 || results[0].Accepted+results[0].Duplicates != 1 || results[1].Accepted+results[1].Duplicates != 1) {
				err = errors.New("concurrent reports lost an acknowledgement")
			}
			done <- err
		})
	}
	close(start)
	for range 2 {
		if err := awaitIntegrationResult(t, ctx, done); err != nil {
			t.Fatal("opposite report order deadlocked or lost authority", err)
		}
	}
	var count int
	if err := f.database.pool.QueryRow(ctx, `SELECT count(DISTINCT publisher_identity_id) FROM control.service_audit_events WHERE id=ANY($1)`,
		[]string{reports[0].Batch.Events[0].EventID, reports[1].Batch.Events[0].EventID}).Scan(&count); err != nil || count != 2 {
		t.Fatal("shared-service reports collapsed different publishers", count, err)
	}
}

func TestIntegrationPublisherObservationReportsShareRunAuthority(t *testing.T) {
	f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
	other := f.sibling(t, "shared-audit-authority", f.now)
	other.start(t, "shared-audit-authority", f.now)
	other = readyPublisherAuditFixture(t, other)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate, err := f.database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if err := holdAuditWrites(ctx, gate, auditWriteOwner{TeamID: text(f.service.TeamID)}); err != nil {
		t.Fatal(err)
	}
	reports := []PublisherObservationReport{publisherAuditReport(t, f, f.now), publisherAuditReport(t, other, f.now)}
	done := make(chan error, 1)
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	workers.Go(func() {
		_, err := f.database.IngestServiceRunObservationReports(ctx, reports, f.now)
		done <- err
	})
	waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), done)
	for _, sender := range []servicePublicationFixture{f, other} {
		read, stop := context.WithTimeout(ctx, time.Second)
		err := f.database.AuthorizeConnectorPeerWatch(read, sender.service.ID, sender.run.RunID, sender.run.RunNumber, sender.run.Token, f.now)
		stop()
		if err != nil {
			t.Fatal("combined audit write excluded an authorized run observation", err)
		}
	}
	if err := gate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := awaitIntegrationResult(t, ctx, done); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationPublisherObservationReportsIncludeAcquisitionWaitInExpiry(t *testing.T) {
	for _, width := range []int{1, 2} {
		t.Run(fmt.Sprintf("reports=%d", width), func(t *testing.T) {
			f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
			reader, _ := openAuditAuthorityReader(t, f)
			config := reader.pool.Config()
			trace := &observationWaitTracer{connectionTracer: config.ConnConfig.Tracer.(*auditAuthorityTracer).connectionTracer,
				boundary: "pool", reached: make(chan struct{}), release: make(chan struct{})}
			config.ConnConfig.Tracer, config.MaxConns = trace, 1
			pool, err := pgxpool.NewWithConfig(t.Context(), config)
			if err != nil {
				t.Fatal(err)
			}
			reader.pool.Close()
			reader.pool = pool
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			conn, err := pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Release()
			var until time.Time
			if err := f.database.pool.QueryRow(ctx, `SELECT publisher_expires_at FROM control.service_runs WHERE id=$1`, f.run.RunID).Scan(&until); err != nil {
				t.Fatal(err)
			}
			reports := make([]PublisherObservationReport, width)
			for i := range reports {
				reports[i] = publisherAuditReport(t, f, f.now)
			}
			done := make(chan error, 1)
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			workers.Go(func() {
				call := context.WithValue(ctx, observationWaitKey{}, true)
				results, err := reader.IngestServiceRunObservationReports(call, reports, until.Add(serviceObservationDeliveryGrace-time.Second))
				if results != nil {
					err = errors.New("expired acquisition returned committed counts")
				}
				done <- err
			})
			select {
			case <-trace.reached:
			case err := <-done:
				t.Fatal("report did not reach pool acquisition", err)
			case <-ctx.Done():
				t.Fatal(context.Cause(ctx))
			}
			timer := time.NewTimer(time.Second)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				t.Fatal(context.Cause(ctx))
			}
			conn.Release()
			if err := awaitIntegrationResult(t, ctx, done); !errors.Is(err, ErrServiceAccess) {
				t.Fatal("pool wait extended original delivery grace", err)
			}
			assertPublisherReportAbsent(t, f, reports...)
		})
	}
}

func TestIntegrationPublisherObservationReportsAcrossControls(t *testing.T) {
	for _, controls := range []int{1, 2} {
		for _, ordinary := range []bool{false, true} {
			t.Run(fmt.Sprintf("controls=%d/ordinary=%t", controls, ordinary), func(t *testing.T) {
				owner, directURL, now := newControlStateIntegrationDatabaseWithURL(t, "publisher_reports_role")
				f := readyPublisherAuditFixture(t, servicePublicationFixtureWithDatabase(t, owner, now))
				other := f.sibling(t, "second", now)
				other.start(t, "first", now)
				other = readyPublisherAuditFixture(t, other)
				config, err := parseDirectConfig(directURL)
				if err != nil {
					t.Fatal(err)
				}
				sqlDB := stdlib.OpenDB(*config)
				t.Cleanup(func() { _ = sqlDB.Close() })
				role := config.Database + "_runtime"
				address := rollingMigrationRuntimeURL(t, sqlDB, directURL, role)
				if *workflowPooler {
					address = testutil.PooledPostgresDatabaseRoleURL(t, address)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				workers := newIntegrationWorkers(t, cancel)
				defer workers.stop()
				reports := []PublisherObservationReport{publisherAuditReport(t, f, now), publisherAuditReport(t, other, now)}
				type reply struct {
					results []ServiceObservationResult
					err     error
				}
				done, start := make(chan reply, controls), make(chan struct{})
				for range controls {
					caller, err := (PoolConfig{URL: address, DisablePreparedStatements: ordinary}).Open(ctx, testStorageKey, "", f.database.managedURLMode)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(caller.Close)
					var current string
					var canCreate bool
					if err := caller.pool.QueryRow(ctx, `SELECT current_user,has_schema_privilege(current_user,'control','CREATE')`).Scan(&current, &canCreate); err != nil || current != role || canCreate {
						t.Fatal("report writer gained schema authority or lost its runtime role", current, canCreate, err)
					}
					workers.Go(func() {
						<-start
						results, err := caller.IngestServiceRunObservationReports(ctx, reports, now)
						done <- reply{results, err}
					})
				}
				close(start)
				accepted, duplicates := 0, 0
				for range controls {
					select {
					case result := <-done:
						if result.err != nil || len(result.results) != 2 {
							t.Fatal("combined reporting failed across roles/controls/execution modes", result.err)
						}
						for _, counts := range result.results {
							accepted += counts.Accepted
							duplicates += counts.Duplicates
						}
					case <-ctx.Done():
						t.Fatal("reports did not settle", context.Cause(ctx))
					}
				}
				if accepted != 2 || duplicates != 2*(controls-1) {
					t.Fatal("controls acknowledged the same events as new", accepted, duplicates)
				}
			})
		}
	}
}
