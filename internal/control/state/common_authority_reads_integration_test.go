package state

import (
	"context"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

func TestIntegrationAuthorityReadWaitsAllowSiblingRenewal(t *testing.T) {
	for _, operation := range []string{"invitation-list", "invitation-revoke", "company-read", "company-read-signed", "company-list-signed"} {
		t.Run(operation, func(t *testing.T) {
			f := newServiceHTTPFixture(t)
			d := f.database
			team, err := d.CreateTeam(t.Context(), authorityTeamRequest(f.project.ActorID), f.now)
			if err != nil {
				t.Fatal(err)
			}
			f.project.TeamID = team.ID
			sibling := f.local(t, "authority-sibling", nil)
			run := f.publish(t, sibling)
			p := companyTestPrincipal(t, d, newOIDCSession(t, d, f.now), f.now)
			if p.IdentityID != f.project.ActorID {
				t.Fatal("authority fixture selected another owner")
			}
			invitation, err := d.CreateTeamInvitation(t.Context(),
				authorityInvitationRequest(p.IdentityID, team.ID, "waiting-member", f.now), f.now)
			if err != nil {
				t.Fatal(err)
			}
			setup, err := d.BeginIdentityConnectionSetup(t.Context(), p, CreateIdentityConnectionRequest{
				TeamID: team.ID, Issuer: "https://company.example", SourceID: "progress-source", Admission: "approval"}, f.now)
			if err != nil {
				t.Fatal(err)
			}
			callers := commonOperationCallers(t, d, false)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			gate, err := d.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			switch operation {
			case "invitation-list", "invitation-revoke":
				_, err = controlstatedb.New(gate).LockTeamInvitation(ctx,
					controlstatedb.LockTeamInvitationParams{TeamID: team.ID, InvitationID: invitation.Invitation.ID})
			case "company-read", "company-read-signed":
				_, err = controlstatedb.New(gate).LockIdentityConnection(ctx,
					controlstatedb.LockIdentityConnectionParams{TeamID: team.ID, ID: setup.ID})
			case "company-list-signed":
				holdCommonPersistence(t, ctx, d, gate, "oidc_assertion_exchanges")
			}
			if err != nil {
				t.Fatal(err)
			}
			proof := managementActorProof(t, d, p.IdentityID, "authority-progress-"+operation, f.now)
			change := func() error {
				caller := callers[0]
				switch operation {
				case "invitation-list":
					_, err := caller.ListTeamInvitations(ctx, p.IdentityID, team.ID, invitation.Invitation.ExpiresAt)
					return err
				case "invitation-revoke":
					return caller.RevokeTeamInvitation(ctx, p.IdentityID, team.ID, invitation.Invitation.ID, f.now)
				case "company-read":
					_, err := caller.ReadCompanyConnections(ctx, p, team.ID, f.now)
					return err
				case "company-read-signed":
					_, err := caller.ReadCompanyConnections(WithCompanyActorProof(ctx, proof, proof.Nonce), p, team.ID, f.now)
					return err
				default:
					_, err := caller.ListCompanyAdmissions(WithCompanyActorProof(ctx, proof, proof.Nonce), p, team.ID, "", f.now)
					return err
				}
			}
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			done := make(chan error, 1)
			workers.Go(func() { done <- change() })
			waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), done)
			progress, stop := context.WithTimeout(ctx, time.Second)
			renewed, err := callers[1].HeartbeatServiceRun(progress, sibling.ID, run.RunID, run.Token, f.now.Add(time.Second),
				ServiceRunHealth{Healthy: true, StreamCapacity: 64})
			stop()
			if err != nil || renewed.State != "ready" {
				t.Fatal("authority read or invitation retirement blocked an unrelated renewal", err)
			}
			if err := gate.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := awaitIntegrationResult(t, ctx, done); err != nil {
				t.Fatal("authority operation failed after its exact resource wait", err)
			}
			workers.Wait()
			if operation == "invitation-list" || operation == "invitation-revoke" {
				var state string
				if err := callers[1].pool.QueryRow(ctx, `SELECT state FROM control.team_invitations WHERE id=$1`,
					invitation.Invitation.ID).Scan(&state); err != nil ||
					operation == "invitation-list" && state != "expired" ||
					operation == "invitation-revoke" && state != "revoked" {
					t.Fatal("invitation retirement was not durable", state, err)
				}
			}
		})
	}
}
