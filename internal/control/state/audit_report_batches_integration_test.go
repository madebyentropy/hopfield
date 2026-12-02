package state

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/madebyentropy/tnl/internal/testutil"
)

type auditInsertTracer struct {
	*connectionTracer
	inserts      atomic.Int64
	owners       atomic.Int64
	privacyReads atomic.Int64
}

func (r *auditInsertTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "-- name: InsertServiceAuditEvents ") {
		r.inserts.Add(1)
	}
	if strings.HasPrefix(data.SQL, "-- name: ListServiceAuditOwners ") {
		r.owners.Add(1)
	}
	if strings.HasPrefix(data.SQL, "-- name: ReadServiceIPKey ") {
		r.privacyReads.Add(1)
	}
	return r.connectionTracer.TraceQueryStart(ctx, conn, data)
}

func TestIntegrationPublisherObservationReportsUseOneInsert(t *testing.T) {
	f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
	seed := publisherAuditReport(t, f, f.now)
	if _, err := f.database.IngestServiceRunObservations(t.Context(), seed.ServiceID, seed.RunID, seed.Token,
		seed.RunNumber, seed.Batch, f.now); err != nil {
		t.Fatal("initialize the existing privacy key", err)
	}
	reader := &Database{storageKey: f.database.storageKey, activity: &queryActivity{}, connections: &connectionActivity{},
		publicationAdmission: newPublicationAdmission(8)}
	config := f.database.pool.Config()
	if *workflowPooler {
		var err error
		config, err = pgxpool.ParseConfig(testutil.PooledPostgresDatabaseURL(t, config.ConnString()))
		if err != nil {
			t.Fatal(err)
		}
	}
	config.MinConns, config.MaxConns = 0, 8
	tracer := &auditInsertTracer{connectionTracer: &connectionTracer{queries: reader.activity, connections: reader.connections}}
	config.ConnConfig.Tracer = tracer
	var err error
	reader.pool, err = pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	reports := make([]PublisherObservationReport, 16)
	for i := range reports {
		reports[i] = publisherAuditReport(t, f, f.now.Add(time.Duration(i)*time.Millisecond))
	}
	for pass := range 2 {
		inserts, owners, privacy := tracer.inserts.Load(), tracer.owners.Load(), tracer.privacyReads.Load()
		results, err := reader.IngestServiceRunObservationReports(t.Context(), reports, f.now.Add(time.Second))
		if err != nil || len(results) != len(reports) {
			t.Fatal("combined insert lost results", results, err)
		}
		for _, result := range results {
			if pass == 0 && result != (ServiceObservationResult{Accepted: 1}) ||
				pass == 1 && result != (ServiceObservationResult{Duplicates: 1}) {
				t.Fatal("combined insert changed a fresh or replayed count", result)
			}
		}
		if got := tracer.inserts.Load() - inserts; got != 1 {
			t.Fatal("compatible publisher reports did not share one insert", got)
		}
		if got := tracer.owners.Load() - owners; got != 2 {
			t.Fatal("compatible reports repeated their saved-owner reads", got)
		}
		if got := tracer.privacyReads.Load() - privacy; got != 1 {
			t.Fatal("compatible reports repeated their shared privacy-key read", got)
		}
		t.Logf("reports=16 events=16 writer_concurrency=1 pass=%d insert_statements=1 owner_reads=2 privacy_reads=1", pass)
	}
}

func TestIntegrationPublisherObservationReportsKeepCrossServiceReportOrder(t *testing.T) {
	first := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
	second := first.sibling(t, "second-report", first.now)
	second.start(t, "second-report", first.now)
	second = readyPublisherAuditFixture(t, second)
	// reverse service-ID order and receipt order. neither may replace report
	// order when several services share one owner's SQL insertion.
	if first.service.ID < second.service.ID {
		first, second = second, first
	}
	a := publisherAuditReport(t, first, first.now.Add(2*time.Second))
	b := publisherAuditReport(t, second, first.now.Add(time.Second))
	repeated := a
	repeated.ReceivedAt = first.now.Add(3 * time.Second)
	results, err := first.database.IngestServiceRunObservationReports(t.Context(), []PublisherObservationReport{a, b, repeated}, first.now.Add(4*time.Second))
	if err != nil || len(results) != 3 || results[0] != (ServiceObservationResult{Accepted: 1}) ||
		results[1] != (ServiceObservationResult{Accepted: 1}) || results[2] != (ServiceObservationResult{Duplicates: 1}) {
		t.Fatal("combined insertion lost first-occurrence results", results, err)
	}
	var ordered, receipts bool
	err = first.database.pool.QueryRow(t.Context(), `SELECT a.cursor<b.cursor,a.received_at=$3 AND b.received_at=$4
		FROM control.service_audit_events a,control.service_audit_events b WHERE a.id=$1 AND b.id=$2`,
		a.Batch.Events[0].EventID, b.Batch.Events[0].EventID, a.ReceivedAt, b.ReceivedAt).Scan(&ordered, &receipts)
	if err != nil || !ordered || !receipts {
		t.Fatal("single insertion reordered reports or replaced the first receipt", ordered, receipts, err)
	}
}
