package state

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type workloadFenceQueryKey struct{}

type workloadFenceRollbackTracer struct {
	*connectionTracer
	ctx           context.Context
	busy          atomic.Bool
	rolled        chan struct{}
	continueRetry chan struct{}
}

func (r *workloadFenceRollbackTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(r.connectionTracer.TraceQueryStart(ctx, conn, data), workloadFenceQueryKey{}, strings.ToLower(data.SQL))
}

func (r *workloadFenceRollbackTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	r.connectionTracer.TraceQueryEnd(ctx, conn, data)
	var busy *pgconn.PgError
	if errors.As(data.Err, &busy) && busy.Code == "55P03" {
		r.busy.Store(true)
	}
	query, _ := ctx.Value(workloadFenceQueryKey{}).(string)
	if query == "rollback" && r.busy.CompareAndSwap(true, false) {
		select {
		case r.rolled <- struct{}{}:
		case <-r.ctx.Done():
			return
		}
		select {
		case <-r.continueRetry:
		case <-r.ctx.Done():
		}
	}
}

func TestIntegrationWorkloadRevocationReleasesParentsForPreviousSessionFirstIssuer(t *testing.T) {
	d, _, session, _, _, now := credentialFenceWorkloads(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	control, err := Open(ctx, d.pool.Config().ConnString(), testStorageKey, "", d.managedURLMode)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	config := control.pool.Config()
	trace := &workloadFenceRollbackTracer{connectionTracer: config.ConnConfig.Tracer.(*connectionTracer), ctx: ctx, rolled: make(chan struct{}, 1), continueRetry: make(chan struct{})}
	config.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	control.pool.Close()
	control.pool = pool
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if _, err := gate.Exec(ctx, `SELECT id FROM control.workload_sessions WHERE id=$1 FOR UPDATE`, session.ID); err != nil {
		t.Fatal(err)
	}
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	done := make(chan error, 1)
	workers.Go(func() { done <- control.RevokeWorkloadSession(ctx, session.ID, session.Credential, now) })
	// pause only after NOWAIT caused a complete rollback. the old issuer can
	// acquire its service while still owning the session: no service/session cycle.
	select {
	case <-trace.rolled:
	case err := <-done:
		t.Fatal("revocation did not retry its busy credential fence", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := lockServiceForRun(ctx, gate, session.ServiceIDs[0]); err != nil {
		t.Fatal("revocation retained a service parent across its retry", err)
	}
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	close(trace.continueRetry)
	if err := awaitIntegrationResult(t, ctx, done); err != nil {
		t.Fatal("revocation did not complete after the previous issuer released its session", err)
	}
	var audits int
	if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM control.workload_audit WHERE workload_session_id=$1 AND event='revoke'`, session.ID).Scan(&audits); err != nil || audits != 1 {
		t.Fatal("whole-transaction retry duplicated its durable acknowledgement", audits, err)
	}
}
