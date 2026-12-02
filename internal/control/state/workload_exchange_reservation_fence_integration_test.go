package state

import (
	"context"
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/failure"
)

func TestIntegrationWorkloadExchangeSessionWaitAllowsIndependentRenewal(t *testing.T) {
	d, request, session, independent, key, now := credentialFenceWorkloads(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if _, err = gate.Exec(ctx, `SELECT id FROM control.workload_sessions WHERE id=$1 FOR UPDATE`, session.ID); err != nil {
		t.Fatal(err)
	}
	call, stop := context.WithCancel(ctx)
	defer stop()
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	done := make(chan error, 1)
	workers.Go(func() {
		_, err := d.ExchangeWorkload(call, request, now)
		done <- err
	})
	pid := waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), done)
	progress := make(chan error, 1)
	workers.Go(func() {
		_, err := d.RenewWorkloadSession(ctx, independent.ID, independent.Credential, signWorkloadRenewal(independent, key), now.Add(31*time.Second))
		progress <- err
	})
	if blocked := observePublisherVisitorPolicyProgress(t, ctx, d, pid, progress); blocked != "" {
		t.Fatal("one exchange's exact session wait queued another job", blocked)
	}
	stop()
	if err := awaitIntegrationResult(t, ctx, done); !failure.Only(err, context.Canceled) {
		t.Fatal("canceled exchange lost its interruption or cleanup failure", err)
	}
	if err := gate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	recovered, err := d.ExchangeWorkload(ctx, request, now)
	if err != nil || recovered.ID != session.ID || recovered.Credential != session.Credential || !recovered.LeaseExpiresAt.Equal(session.LeaseExpiresAt) {
		t.Fatal("canceled exchange changed its committed credential or fixed lease", recovered.ID, err)
	}
}

func TestIntegrationWorkloadExchangeMissingNonceReservationIsExact(t *testing.T) {
	d, request, _, independent, key, now := credentialFenceWorkloads(t)
	request.Nonce = "new_nonce_for_reservation"
	github := *request.Execution.GitHub
	github.RunID, github.CheckRunID, github.JTI = "555", "666", "reserved-assertion"
	request.Execution.GitHub = &github
	// the independent key owns the new execution; no session row exists yet.
	request.PublicKey = key.Public().(ed25519.PublicKey)
	signWorkloadRequest(&request, key)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	for _, reservation := range workloadExchangeReservations(request) {
		if _, err := gate.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, reservation); err != nil {
			t.Fatal(err)
		}
	}
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	done := make(chan error, 2)
	results := make(chan WorkloadSession, 2)
	for range 2 {
		workers.Go(func() {
			session, err := d.ExchangeWorkload(ctx, request, now)
			results <- session
			done <- err
		})
	}
	pid := waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), done)
	progress := make(chan error, 1)
	workers.Go(func() {
		_, err := d.RenewWorkloadSession(ctx, independent.ID, independent.Credential, signWorkloadRenewal(independent, key), now.Add(31*time.Second))
		progress <- err
	})
	if blocked := observePublisherVisitorPolicyProgress(t, ctx, d, pid, progress); blocked != "" {
		t.Fatal("missing execution reservation queued an independent job", blocked)
	}
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := awaitIntegrationResult(t, ctx, done); err != nil {
			t.Fatal(err)
		}
	}
	first, second := <-results, <-results
	if first.ID != second.ID || first.Credential != second.Credential || !first.LeaseExpiresAt.Equal(second.LeaseExpiresAt) {
		t.Fatal("concurrent exact exchanges did not converge on one fixed credential")
	}
}
