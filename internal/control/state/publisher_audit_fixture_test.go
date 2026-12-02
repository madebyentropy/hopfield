package state

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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

func publisherAuditFixtureBatch(t *testing.T, f servicePublicationFixture) serviceaudit.Batch {
	t.Helper()
	return serviceaudit.Batch{Events: []serviceaudit.Observation{{
		EventID: serviceaudit.NewID(), ServiceID: f.service.ID, ServiceKind: "service",
		RunID: f.run.RunID, RunNumber: f.run.RunNumber, VisitorConnectionID: mustOpaqueID(t, opaqueid.VisitorConnectionPrefix),
		SourceIP: "192.0.2.10", EventType: "http.decision", Outcome: "allowed", OccurredAt: f.now,
	}}}
}

type auditAuthorityTracer struct {
	*connectionTracer
	begins                                                atomic.Int64
	batches, guards, reads, inserts, owners, privacyReads atomic.Int64
}

func (r *auditAuthorityTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.countAuditStatement(data.SQL)
	if strings.EqualFold(strings.TrimSpace(data.SQL), "begin") {
		r.begins.Add(1)
	}
	return r.connectionTracer.TraceQueryStart(ctx, conn, data)
}

func (r *auditAuthorityTracer) countAuditStatement(sql string) {
	switch diagnosticQueryName(sql) {
	case "LockServiceRunForAudit":
		r.guards.Add(1)
	case "ReadPublisherAuditRun":
		r.reads.Add(1)
	case "InsertServiceAuditEvents", "AppendFreshPublisherAudit":
		r.inserts.Add(1)
	case "ListServiceAuditOwners":
		r.owners.Add(1)
	case "ReadServiceIPKey":
		r.privacyReads.Add(1)
	}
}

func (r *auditAuthorityTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	r.batches.Add(1)
	return ctx
}

func (r *auditAuthorityTracer) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	r.countAuditStatement(data.SQL)
}

func (*auditAuthorityTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func openAuditAuthorityReader(t *testing.T, f servicePublicationFixture) (*Database, *auditAuthorityTracer) {
	t.Helper()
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
	tracer := &auditAuthorityTracer{connectionTracer: &connectionTracer{queries: reader.activity, connections: reader.connections}}
	config.ConnConfig.Tracer = tracer
	var err error
	reader.pool, err = pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reader.Close)
	return reader, tracer
}

func assertAuditAuthorityIdle(t *testing.T, database *Database) {
	t.Helper()
	database.activity.mu.Lock()
	defer database.activity.mu.Unlock()
	database.activity.reapGuards()
	if len(database.activity.active) != 0 || len(database.activity.guards) != 0 || database.activity.omitted != 0 {
		t.Fatal("authority operation retained a finished query or guard")
	}
}
