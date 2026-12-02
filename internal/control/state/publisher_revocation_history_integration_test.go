package state

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
)

func TestIntegrationPublisherRevocationProtectsNamespaceRunHistory(t *testing.T) {
	for _, kind := range []string{"identity", "grant"} {
		t.Run(kind, func(t *testing.T) {
			d, now, actor, team := newAuthorityTeam(t)
			historical, publisher := managementAllocation(t, d, team.ID, actor, now)
			prepared, err := d.PrepareServiceRun(t.Context(), historical.ID, publisher, "historical-parent", now,
				ServiceRunRequest{Metadata: historical.ServiceMetadata})
			if err != nil {
				t.Fatal(err)
			}
			if err := d.CloseServiceRun(t.Context(), historical.ID, prepared.RunID, prepared.Token, now); err != nil {
				t.Fatal(err)
			}
			active, err := d.AllocatePublisherService(t.Context(), publisher, AllocateServiceRequest{
				Invocation:    mustOpaqueID(t, opaqueid.InvocationPrefix),
				Configuration: ProjectServiceConfiguration{Target: "localhost:3000"},
			}, now)
			if err != nil {
				t.Fatal(err)
			}
			run, err := d.PrepareServiceRun(t.Context(), active.ID, publisher, "active-parent", now,
				ServiceRunRequest{Metadata: active.ServiceMetadata})
			if err != nil {
				t.Fatal(err)
			}
			caller, _ := openAuditAuthorityReader(t, servicePublicationFixture{database: d})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			tx, err := caller.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, tx)
			if _, err := controlstatedb.New(tx).LockLocalTeamForSession(ctx, team.ID); err != nil {
				t.Fatal(err)
			}
			grant := ""
			if kind == "grant" {
				grant = publisher.GrantID
			}
			if _, err := publisherRevocationParents(ctx, tx, team.ID, publisher.ID, grant, true); err != nil {
				t.Fatal(err)
			}
			check, err := d.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, check)
			if _, err := check.Exec(ctx, `SELECT id FROM control.services WHERE id=$1 FOR NO KEY UPDATE NOWAIT`,
				historical.ID); err != nil {
				t.Fatal("historical namespace reference unnecessarily excluded a non-key writer", err)
			}
			_, err = check.Exec(ctx, `SELECT id FROM control.services WHERE id=$1 FOR UPDATE NOWAIT`, historical.ID)
			var conflict *pgconn.PgError
			if !errors.As(err, &conflict) || conflict.Code != "55P03" {
				t.Fatal("revocation omitted a historical parent without an exact service grant", err)
			}
			if err := check.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if kind == "identity" {
				err = caller.RevokePublisherIdentity(ctx, team.ID, publisher.ID, actor, now)
			} else {
				err = caller.RevokePublisherGrant(ctx, team.ID, publisher.ID, publisher.GrantID, actor, now)
			}
			if err != nil {
				t.Fatal("namespace history revocation failed", err)
			}
			var closed bool
			if err := d.pool.QueryRow(ctx, `SELECT closed_at IS NOT NULL FROM control.service_runs WHERE id=$1`,
				run.RunID).Scan(&closed); err != nil || !closed {
				t.Fatal("history protection left the active namespace run open", closed, err)
			}
		})
	}
}
