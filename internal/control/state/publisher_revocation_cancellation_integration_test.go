package state

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/failure"
)

func TestIntegrationPublisherRevocationCancellationDuringPublication(t *testing.T) {
	for _, kind := range []string{"identity", "grant"} {
		t.Run(kind, func(t *testing.T) {
			f := newServicePublicationFixture(t)
			actor := f.actor(t)
			caller, _ := openAuditAuthorityReader(t, f)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			snapshot := func() string {
				t.Helper()
				var result string
				if err := f.database.pool.QueryRow(ctx, `SELECT jsonb_build_array(
					(SELECT to_jsonb(publisher) FROM control.publisher_identities publisher WHERE id=$1),
					(SELECT jsonb_agg(grant_record ORDER BY id) FROM control.publisher_grants grant_record WHERE publisher_identity_id=$1),
					(SELECT jsonb_agg(run ORDER BY id) FROM control.service_runs run WHERE publisher_identity_id=$1),
					(SELECT jsonb_agg(slot ORDER BY publisher_connection_id) FROM control.service_connection_slots slot
						WHERE service_run_id IN(SELECT id FROM control.service_runs WHERE publisher_identity_id=$1)))::text`,
					f.publisher.ID).Scan(&result); err != nil {
					t.Fatal(err)
				}
				return result
			}
			before := snapshot()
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
			call, stop := context.WithCancel(ctx)
			defer stop()
			done := make(chan error, 1)
			workers.Go(func() {
				if kind == "identity" {
					done <- caller.RevokePublisherIdentity(call, f.service.TeamID, f.publisher.ID, actor, f.now)
				} else {
					done <- caller.RevokePublisherGrant(call, f.service.TeamID, f.publisher.ID, f.publisher.GrantID, actor, f.now)
				}
			})
			waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), done)
			stop()
			err = awaitIntegrationResult(t, ctx, done)
			assertPublisherRevocationInterruption(t, err, context.Canceled)
			if IsUnavailable(err) {
				t.Fatal("revocation cancellation or its cleanup failure became temporary overload", err)
			}
			if after := snapshot(); after != before {
				t.Fatal("canceled revocation changed saved publisher, grant, run, or connection facts")
			}
			if err := caller.AuthorizeConnectorPeerWatch(ctx, f.service.ID, f.run.RunID,
				f.run.RunNumber, f.run.Token, f.now); err != nil {
				t.Fatal("canceled revocation leaked authority locks or disabled its run", err)
			}
			var count int
			if err := f.database.pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events
				WHERE publisher_identity_id=$1 AND event_type='publisher.revoke'`, f.publisher.ID).Scan(&count); err != nil || count != 0 {
				t.Fatal("canceled revocation committed an audit fact", count, err)
			}
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			workers.Wait()
		})
	}
}

func assertPublisherRevocationInterruption(t *testing.T, err, cause error) {
	t.Helper()
	if !errors.Is(err, cause) {
		t.Fatal("interrupted revocation hid or replaced its operation/cleanup result", err)
	}
	var cleanup *RollbackFailure
	if errors.As(err, &cleanup) {
		if cleanup == nil || !failure.Only(err, cleanup) ||
			!failure.Only(cleanup.OperationErr, cause) || cleanup.RollbackErr == nil {
			t.Fatal("revocation interruption included an unaccounted failure", err)
		}
		t.Logf("interrupted=true cleanup_failed=true rollback=%v", cleanup)
	} else if !failure.Only(err, cause) {
		t.Fatal("revocation interruption hid an independent operation failure", err)
	}
}
