package state

import (
	"context"
	"errors"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
)

type preparationCounterRetryTracer struct {
	*connectionTracer
	busy atomic.Int32
}

func (r *preparationCounterRetryTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	r.connectionTracer.TraceQueryEnd(ctx, conn, data)
	var busy *pgconn.PgError
	if errors.As(data.Err, &busy) && busy.Code == "55P03" {
		r.busy.Add(1)
	}
}

// an older capacity writer can own service -> wait for run while replacement
// owns run -> needs the counter. retry from a clean rollback instead of making
// a cycle or holding a mutable service row through the replacement's waits.
func TestIntegrationPreparationCounterRetryReleasesRunForCapacity(t *testing.T) {
	f := newNativeServiceAdmissionFixture(t)
	d := f.database
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	certificate := newServiceAdmissionCertificate(t, f)
	ingress := registerNativeServiceAdmissionIngress(t, ctx, f, "counter-retry")
	visitor := mustOpaqueID(t, opaqueid.VisitorConnectionPrefix)
	source := netip.MustParseAddr("192.0.2.30")
	if _, err := d.AdmitPublicServiceVisitor(ctx, ingress.IngressLeaseIdentity, PrimaryIngressPoolID, visitor,
		f.service.Endpoint.Port, source, time.Now()); err != nil {
		t.Fatal(err)
	}
	control, err := Open(ctx, d.pool.Config().ConnString(), testStorageKey, "", d.managedURLMode)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	config := control.pool.Config()
	trace := &preparationCounterRetryTracer{connectionTracer: config.ConnConfig.Tracer.(*connectionTracer)}
	config.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	control.pool.Close()
	control.pool = pool
	if _, err := d.pool.Exec(ctx, `UPDATE control.service_runs SET publisher_expires_at=$2,serving_until=$2 WHERE id=$1`, f.run.RunID, time.Now()); err != nil {
		t.Fatal(err)
	}
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if _, err := controlstatedb.New(gate).ObserveServiceRun(ctx,
		controlstatedb.ObserveServiceRunParams{ID: f.run.RunID, ServiceID: f.service.ID}); err != nil {
		t.Fatal(err)
	}
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	prepared := make(chan error, 1)
	var result ServiceRunPreparation
	entered := time.Now()
	workers.Go(func() {
		var err error
		result, err = control.PrepareServiceRun(ctx, f.service.ID, f.publisher, "counter-retry",
			entered, ServiceRunRequest{Metadata: f.service.ServiceMetadata})
		prepared <- err
	})
	writer := waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), prepared)
	capacity := make(chan error, 1)
	workers.Go(func() {
		_, err := control.AuthorizeServiceClientCertificate(ctx, f.service.ID, f.run.RunID, f.run.Token,
			visitor, f.run.RunNumber, source, f.service.Endpoint.Port, certificate, time.Now())
		capacity <- err
	})
	reader := waitForPostgresBlock(t, ctx, d, writer, capacity)
	assertServiceHTTPAdmissionBlockedQuery(t, ctx, d, reader, "-- name: ObserveServiceRun")
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := awaitIntegrationResult(t, ctx, capacity); !failure.Only(err, ErrServiceAccess) {
		t.Fatal("expired capacity contender lost its denial", err)
	}
	if err := awaitIntegrationResult(t, ctx, prepared); err != nil {
		t.Fatal("replacement did not retry after releasing its run", err)
	}
	if trace.busy.Load() == 0 {
		t.Fatal("fixture did not exercise a busy final counter")
	}
	if result.RunNumber != f.run.RunNumber+1 || result.ExpiresAt.After(entered.Add(2*time.Minute)) {
		t.Fatal("retry changed run numbering or extended the original preparation deadline")
	}
	var next, open int64
	if err := d.pool.QueryRow(ctx, `SELECT next_run_number,
		(SELECT count(*) FROM control.service_runs WHERE service_id=$1 AND closed_at IS NULL)
		FROM control.services WHERE id=$1`, f.service.ID).Scan(&next, &open); err != nil || next != result.RunNumber+1 || open != 1 {
		t.Fatal("retry committed a partial settlement, number, or duplicate run", next, open, err)
	}
	if err := d.CloseServiceRun(ctx, f.service.ID, result.RunID, result.Token, time.Now()); err != nil {
		t.Fatal(err)
	}
	assertAssignmentTotals(t, d.pool, 0)
	t.Logf("counter busy retries=%d; one number committed; original preparation deadline retained; reserved_assignments=0", trace.busy.Load())
}
