package state

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

func TestIntegrationPublisherRevocationOrdersCrossAuditParents(t *testing.T) {
	first := newServicePublicationFixture(t)
	second := first.sibling(t, "other-revocation", first.now)
	second.start(t, "other-revocation", first.now)
	unrelated := first.sibling(t, "unrelated-revocation", first.now)
	unrelated.start(t, "unrelated-revocation", first.now)
	actor := first.actor(t)
	member, err := controlstatedb.New(first.database.pool).GetTeamActorContext(t.Context(),
		controlstatedb.GetTeamActorContextParams{TeamID: first.service.TeamID, IdentityID: actor})
	if err != nil {
		t.Fatal(err)
	}
	addGrant := func(publisher PublisherIdentity, service ServiceRecord) {
		t.Helper()
		if _, err := first.database.CreatePublisherGrant(t.Context(), CreatePublisherGrantRequest{
			PublisherIdentityID: publisher.ID,
			Scope:               PublisherScope{TeamID: service.TeamID, Kind: "service", ServiceID: service.ID},
			EditorID:            actor, EditorMembershipID: member.ActorMembershipID,
			PolicyRevision: uint64(member.PolicyRevision), Now: first.now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// each publisher has one active service and an audit-only grant for the
	// other's service. taking only active parents would permit a late FK cycle.
	addGrant(first.publisher, second.service)
	addGrant(second.publisher, first.service)
	caller, _ := openAuditAuthorityReader(t, first)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate, err := first.database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if err := controlstatedb.New(gate).LockServiceAuditClock(ctx,
		controlstatedb.LockServiceAuditClockParams{TeamID: text(first.service.TeamID)}); err != nil {
		t.Fatal(err)
	}
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	one, two := make(chan error, 1), make(chan error, 1)
	workers.Go(func() {
		one <- caller.RevokePublisherIdentity(ctx, first.service.TeamID, first.publisher.ID, actor, first.now)
	})
	firstPID := waitForPostgresBlock(t, ctx, first.database, int32(gate.Conn().PgConn().PID()), one)
	workers.Go(func() {
		two <- caller.RevokePublisherIdentity(ctx, second.service.TeamID, second.publisher.ID, actor, first.now)
	})
	waitForPostgresBlock(t, ctx, first.database, firstPID, two)
	progress, stop := context.WithTimeout(ctx, time.Second)
	_, err = caller.HeartbeatServiceRun(progress, unrelated.service.ID, unrelated.run.RunID,
		unrelated.run.Token, first.now.Add(time.Second), ServiceRunHealth{Healthy: true, StreamCapacity: 64})
	stop()
	if err != nil {
		t.Fatal("cross-parent revocations excluded an unrelated publisher", err)
	}
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, done := range []<-chan error{one, two} {
		if err := awaitIntegrationResult(t, ctx, done); err != nil {
			t.Fatal("sorted active/audit parent revocation failed", err)
		}
	}
	for _, f := range []servicePublicationFixture{first, second} {
		if err := caller.AuthorizeConnectorPeerWatch(ctx, f.service.ID, f.run.RunID,
			f.run.RunNumber, f.run.Token, first.now); !errors.Is(err, ErrServiceAccess) {
			t.Fatal("cross-parent revocation left its active run authorized", err)
		}
		var revoked int
		if err := first.database.pool.QueryRow(ctx, `SELECT count(*) FROM control.publisher_grants
			WHERE publisher_identity_id=$1 AND revoked_at IS NOT NULL`, f.publisher.ID).Scan(&revoked); err != nil || revoked != 2 {
			t.Fatal("cross-parent revocation lost an active or audit-only grant", revoked, err)
		}
	}
	workers.Wait()
}
