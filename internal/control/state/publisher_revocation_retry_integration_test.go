package state

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
)

type publisherRevocationPauseTracer struct {
	*auditAuthorityTracer
	beforePublisher chan chan struct{}
	enabled         atomic.Bool
}

func (r *publisherRevocationPauseTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = r.auditAuthorityTracer.TraceQueryStart(ctx, conn, data)
	if r.enabled.Load() && strings.HasPrefix(data.SQL, "-- name: LockPublisherIdentity ") {
		proceed := make(chan struct{})
		select {
		case r.beforePublisher <- proceed:
			select {
			case <-proceed:
			case <-ctx.Done():
			}
		case <-ctx.Done():
		}
	}
	return ctx
}

func TestIntegrationPublisherRevocationBoundsInventoryRetries(t *testing.T) {
	for _, kind := range []string{"identity", "grant"} {
		t.Run(kind, func(t *testing.T) {
			d, now, actor, team := newAuthorityTeam(t)
			first, publisher := managementAllocation(t, d, team.ID, actor, now)
			services := []ServiceRecord{first}
			for range publisherRevocationAttempts - 1 {
				service, err := d.AllocatePublisherService(t.Context(), publisher, AllocateServiceRequest{
					Invocation:    mustOpaqueID(t, opaqueid.InvocationPrefix),
					Configuration: ProjectServiceConfiguration{Target: "localhost:3000"},
				}, now)
				if err != nil {
					t.Fatal(err)
				}
				services = append(services, service)
			}
			caller, trace := openAuditAuthorityReader(t, servicePublicationFixture{database: d})
			config := caller.pool.Config()
			paused := &publisherRevocationPauseTracer{auditAuthorityTracer: trace, beforePublisher: make(chan chan struct{})}
			paused.enabled.Store(true)
			config.ConnConfig.Tracer = paused
			caller.pool.Close()
			var err error
			caller.pool, err = pgxpool.NewWithConfig(t.Context(), config)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			done := make(chan error, 1)
			workers.Go(func() {
				if kind == "identity" {
					done <- caller.RevokePublisherIdentity(ctx, team.ID, publisher.ID, actor, now)
				} else {
					done <- caller.RevokePublisherGrant(ctx, team.ID, publisher.ID, publisher.GrantID, actor, now)
				}
			})
			for attempt, service := range services {
				var proceed chan struct{}
				select {
				case proceed = <-paused.beforePublisher:
				case err := <-done:
					t.Fatal("revocation stopped before the inventory retry budget", attempt, err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if trace.begins.Load() != int64(attempt+1) {
					t.Fatal("revocation retained an attempt or exceeded its retry budget", trace.begins.Load(), attempt)
				}
				// pause before sending the real publisher lock, after the first
				// inventory has closed its cursor. an unchanged preparation
				// commits a new parent under the same namespace grant.
				if _, err := d.PrepareServiceRun(ctx, service.ID, publisher, "inventory-churn", now,
					ServiceRunRequest{Metadata: service.ServiceMetadata}); err != nil {
					t.Fatal("inventory retry retained a parent or publisher fence", err)
				}
				close(proceed)
			}
			err = awaitIntegrationResult(t, ctx, done)
			if !failure.Only(err, errPublisherRevocationInventoryChanged) || !IsUnavailable(err) ||
				trace.begins.Load() != publisherRevocationAttempts {
				t.Fatal("inventory exhaustion changed its error or retried beyond eight clean attempts", err, trace.begins.Load())
			}
			var intact bool
			if err := d.pool.QueryRow(ctx, `SELECT publisher.revoked_at IS NULL AND grant_record.revoked_at IS NULL
				AND (SELECT count(*) FROM control.service_runs WHERE publisher_identity_id=$1 AND closed_at IS NULL)=$3
				AND NOT EXISTS(SELECT 1 FROM control.service_audit_events WHERE publisher_identity_id=$1 AND event_type='publisher.revoke')
				FROM control.publisher_identities publisher JOIN control.publisher_grants grant_record
					ON grant_record.publisher_identity_id=publisher.id AND grant_record.id=$2
				WHERE publisher.id=$1`, publisher.ID, publisher.GrantID, publisherRevocationAttempts).Scan(&intact); err != nil || !intact {
				t.Fatal("inventory exhaustion committed partial revocation", intact, err)
			}
			// a separate request can finish once churn stops. it must release
			// every parent, publisher, connection, and admission reservation.
			paused.enabled.Store(false)
			if kind == "identity" {
				err = caller.RevokePublisherIdentity(ctx, team.ID, publisher.ID, actor, now)
			} else {
				err = caller.RevokePublisherGrant(ctx, team.ID, publisher.ID, publisher.GrantID, actor, now)
			}
			if err != nil {
				t.Fatal("clean revocation could not finish after inventory exhaustion", err)
			}
			workers.Wait()
			assertAuditAuthorityIdle(t, caller)
			t.Logf("revocation=%s clean_inventory_rollbacks=%d partial_revocation=false", kind, publisherRevocationAttempts)
		})
	}
}
