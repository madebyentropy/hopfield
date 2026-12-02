package state

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

func TestIntegrationPublisherRevocationRechecksPublicationInventory(t *testing.T) {
	for _, kind := range []string{"identity", "grant"} {
		t.Run(kind, func(t *testing.T) {
			f := newServicePublicationFixture(t)
			actor := f.actor(t)
			member, err := controlstatedb.New(f.database.pool).GetTeamActorContext(t.Context(),
				controlstatedb.GetTeamActorContextParams{TeamID: f.service.TeamID, IdentityID: actor})
			if err != nil {
				t.Fatal(err)
			}
			service, err := f.database.CreateServiceAt(t.Context(), f.service.TeamID, actor, "new-parent", "new-parent",
				ServicePlacement{}, f.now, ServiceMetadata{}, &ProjectServiceConfiguration{Target: "localhost:3000"})
			if err != nil {
				t.Fatal(err)
			}
			grant, err := f.database.CreatePublisherGrant(t.Context(), CreatePublisherGrantRequest{
				PublisherIdentityID: f.publisher.ID,
				Scope:               PublisherScope{TeamID: f.service.TeamID, Kind: "service", ServiceID: service.ID},
				EditorID:            actor, EditorMembershipID: member.ActorMembershipID,
				PolicyRevision: uint64(member.PolicyRevision), Now: f.now,
			})
			if err != nil {
				t.Fatal(err)
			}
			publisher := f.publisher
			publisher.GrantID = grant
			publisher.Scope = PublisherScope{TeamID: f.service.TeamID, Kind: "service", ServiceID: service.ID}
			caller, trace := openAuditAuthorityReader(t, f)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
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
			prepared, revoked := make(chan error, 1), make(chan error, 1)
			var preparation ServiceRunPreparation
			// preparation is unchanged from the parent. its new run is not
			// visible to the revoker until its foreign-key transaction commits.
			workers.Go(func() {
				var err error
				preparation, err = f.database.PrepareServiceRun(ctx, service.ID, publisher, "concurrent-parent", f.now,
					ServiceRunRequest{Metadata: service.ServiceMetadata})
				prepared <- err
			})
			clockPID := int32(gate.Conn().PgConn().PID())
			preparePID := waitForPostgresBlock(t, ctx, f.database, clockPID, prepared)
			workers.Go(func() {
				if kind == "identity" {
					revoked <- caller.RevokePublisherIdentity(ctx, f.service.TeamID, f.publisher.ID, actor, f.now)
				} else {
					revoked <- caller.RevokePublisherGrant(ctx, f.service.TeamID, f.publisher.ID, f.publisher.GrantID, actor, f.now)
				}
			})
			revokePID := waitForSiblingRevocationBlock(t, ctx, f.database, clockPID, preparePID, revoked)
			var query string
			if err := f.database.pool.QueryRow(ctx, `SELECT query FROM pg_stat_activity WHERE pid=$1`, revokePID).Scan(&query); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(query, "-- name: LockPublisherIdentity ") {
				t.Fatal("revocation did not wait on preparation's publisher foreign-key fence", query)
			}
			if trace.begins.Load() != 1 {
				t.Fatal("revocation retried before its publication inventory changed", trace.begins.Load())
			}
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := awaitIntegrationResult(t, ctx, prepared); err != nil {
				t.Fatal("concurrent revocation broke the already admitted preparation", err)
			}
			if err := awaitIntegrationResult(t, ctx, revoked); err != nil {
				t.Fatal("revocation did not settle the committed publication inventory", err)
			}
			wantAttempts := int64(1)
			if kind == "identity" {
				wantAttempts = 2
			}
			if trace.begins.Load() != wantAttempts {
				t.Fatal("revocation missed or unnecessarily retried changed parents", trace.begins.Load(), wantAttempts)
			}
			t.Logf("revocation=%s publisher_fk_wait=true transaction_attempts=%d", kind, trace.begins.Load())
			var closed bool
			if err := f.database.pool.QueryRow(ctx, `SELECT closed_at IS NOT NULL FROM control.service_runs WHERE id=$1`,
				preparation.RunID).Scan(&closed); err != nil || closed != (kind == "identity") {
				t.Fatal("revocation missed its new run or closed another grant's run", closed, err)
			}
			if err := f.database.AuthorizeConnectorPeerWatch(ctx, f.service.ID, f.run.RunID,
				f.run.RunNumber, f.run.Token, f.now); !errors.Is(err, ErrServiceAccess) {
				t.Fatal("original revoked run retained its authority", err)
			}
			_, err = f.database.StartServiceRun(ctx, service.ID, preparation.RunID, preparation.RunNumber, publisher, f.now)
			if kind == "identity" {
				if !errors.Is(err, ErrServiceAccess) {
					t.Fatal("revoked identity could start its concurrently prepared run", err)
				}
			} else if err != nil {
				t.Fatal("revoking one grant invalidated another grant's admitted preparation", err)
			}
			workers.Wait()
		})
	}
}
