package state

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/madebyentropy/tnl/internal/policy/visitorscope"
)

// establish the policy snapshot while a real sibling preparation owns the
// publication guard. releasing the row holder makes that preparation commit
// before the policy reader can lock the service.
func TestIntegrationPublisherPolicySnapshotAfterSiblingPrepare(t *testing.T) {
	f := newServicePublicationFixture(t)
	d, now := f.database, f.now
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	metadata := f.service.ServiceMetadata
	metadata.PublisherPool = true
	service, err := d.CreateServiceAt(ctx, f.service.TeamID, f.actor(t), "shared-policy", "shared-policy",
		ServicePlacement{}, now, metadata, &ProjectServiceConfiguration{Target: "http://localhost:3000"})
	if err != nil {
		t.Fatal(err)
	}
	enroll := func() PublisherIdentity {
		t.Helper()
		enrollment := publisherEnrollment(t, d, serviceTestAuthority{TeamID: service.TeamID, ActingIdentityID: f.actor(t)},
			PublisherScope{TeamID: service.TeamID, Kind: "service", ServiceID: service.ID}, now)
		public, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		publisher, err := d.RedeemPublisherEnrollment(ctx, enrollment.Key, public, now)
		if err != nil {
			t.Fatal(err)
		}
		return publisher
	}
	first, sibling := enroll(), enroll()
	prepared, err := d.PrepareServiceRun(ctx, service.ID, first, "first", now, ServiceRunRequest{Metadata: service.ServiceMetadata})
	if err != nil {
		t.Fatal(err)
	}
	run, err := d.StartServiceRun(ctx, service.ID, prepared.RunID, prepared.RunNumber, first, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.PrepareVisitorSigningKeys(ctx, testVisitorIssuer, now); err != nil {
		t.Fatal(err)
	}
	tracer := &policyConflictTracer{t: t}
	config := d.pool.Config()
	config.MaxConns = 8
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	reader := &Database{pool: pool, storageKey: d.storageKey}
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if err := lockEnabledService(ctx, gate, service.ID); err != nil {
		t.Fatal(err)
	}
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	written, read := make(chan error, 1), make(chan error, 1)
	workers.Go(func() {
		_, err := d.PrepareServiceRun(ctx, service.ID, sibling, "sibling", now, ServiceRunRequest{Metadata: service.ServiceMetadata})
		written <- err
	})
	writer := waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), written)
	workers.Go(func() {
		call, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		_, err := reader.readPublisherVisitorPolicyTransaction(call, visitorscope.Scope{Kind: visitorscope.Service, ID: service.ID},
			run.RunID, run.RunNumber, run.Token, 0, now, "")
		read <- err
	})
	waitForPostgresBlock(t, ctx, d, writer, read)
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := awaitIntegrationResult(t, ctx, written); err != nil {
		t.Fatal("sibling preparation failed", err)
	}
	if err := awaitIntegrationResult(t, ctx, read); err != nil {
		t.Fatal("sibling preparation invalidated the policy observation", err)
	}
}

type policyConflictTracer struct{ t *testing.T }
type policyConflictQueryKey struct{}

func (r *policyConflictTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, policyConflictQueryKey{}, diagnosticQueryName(data.SQL))
}

func (r *policyConflictTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	var pgErr *pgconn.PgError
	if errors.As(data.Err, &pgErr) && pgErr != nil {
		r.t.Logf("policy query=%s SQLSTATE=%s", ctx.Value(policyConflictQueryKey{}), pgErr.Code)
	}
}
