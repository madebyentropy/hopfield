package state

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

func TestIntegrationPublisherRevocationParentCursorCrossesPageBoundary(t *testing.T) {
	f := newServicePublicationFixture(t)
	actor := f.actor(t)
	q := controlstatedb.New(f.database.pool)
	member, err := q.GetTeamActorContext(t.Context(),
		controlstatedb.GetTeamActorContextParams{TeamID: f.service.TeamID, IdentityID: actor})
	if err != nil {
		t.Fatal(err)
	}
	create := func(name string) ServiceRecord {
		t.Helper()
		service, err := f.database.CreateServiceAt(t.Context(), f.service.TeamID, actor, name, name,
			ServicePlacement{}, f.now, ServiceMetadata{}, &ProjectServiceConfiguration{Target: "localhost:3000"})
		if err != nil {
			t.Fatal(err)
		}
		return service
	}
	// one live parent plus 256 audit-only parents requires a second cursor
	// page. use actual grant/service writes with constraints and audit enabled.
	for index := range 256 {
		service := create(fmt.Sprintf("parent-%03d", index))
		if _, err := f.database.CreatePublisherGrant(t.Context(), CreatePublisherGrantRequest{
			PublisherIdentityID: f.publisher.ID,
			Scope:               PublisherScope{TeamID: f.service.TeamID, Kind: "service", ServiceID: service.ID},
			EditorID:            actor, EditorMembershipID: member.ActorMembershipID,
			PolicyRevision: uint64(member.PolicyRevision), Now: f.now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	outside := create("unreferenced-parent")
	caller, _ := openAuditAuthorityReader(t, f)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := caller.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, tx)
	locked := controlstatedb.New(tx)
	if _, err := locked.LockLocalTeamForSession(ctx, f.service.TeamID); err != nil {
		t.Fatal(err)
	}
	before, err := publisherRevocationParents(ctx, tx, f.service.TeamID, f.publisher.ID, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := locked.LockPublisherIdentity(ctx, f.publisher.ID); err != nil {
		t.Fatal(err)
	}
	after, err := publisherRevocationParents(ctx, tx, f.service.TeamID, f.publisher.ID, "", false)
	if err != nil || before != after {
		t.Fatal("bounded parent iteration changed an unchanged inventory", before, after, err)
	}
	var cursors int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_cursors WHERE name='publisher_revocation_parents'`).Scan(&cursors); err != nil || cursors != 0 {
		t.Fatal("parent iteration retained its cursor snapshot after success", cursors, err)
	}
	var last string
	if err := tx.QueryRow(ctx, `SELECT service_id FROM control.publisher_grants
		WHERE publisher_identity_id=$1 AND kind='service'
		ORDER BY service_id COLLATE "C" DESC LIMIT 1`, f.publisher.ID).Scan(&last); err != nil {
		t.Fatal(err)
	}
	check, err := f.database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, check)
	_, err = check.Exec(ctx, `SELECT id FROM control.services WHERE id=$1 FOR UPDATE NOWAIT`, last)
	var blocked *pgconn.PgError
	if !errors.As(err, &blocked) || blocked.Code != "55P03" {
		t.Fatal("the last cursor page did not retain its service parent lock", err)
	}
	if err := check.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	independent, err := f.database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, independent)
	if _, err := independent.Exec(ctx, `SELECT id FROM control.services WHERE id=$1 FOR UPDATE NOWAIT`, outside.ID); err != nil {
		t.Fatal("parent iteration locked an unrelated service", err)
	}
}
