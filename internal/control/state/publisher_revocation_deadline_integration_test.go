package state

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/oidc"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/failure"
)

func TestIntegrationPublisherRevocationRechecksEditorAfterPublicationWait(t *testing.T) {
	for _, kind := range []string{"identity", "grant"} {
		for _, change := range []string{"expired-proof", "revoked-session"} {
			t.Run(kind+"/"+change, func(t *testing.T) {
				d, now, actor, team := newAuthorityTeam(t)
				member, err := controlstatedb.New(d.pool).GetTeamActorContext(t.Context(),
					controlstatedb.GetTeamActorContextParams{TeamID: team.ID, IdentityID: actor})
				if err != nil {
					t.Fatal(err)
				}
				service, err := d.CreateServiceAt(t.Context(), team.ID, actor, "deadline", "deadline",
					ServicePlacement{}, now, ServiceMetadata{}, &ProjectServiceConfiguration{Target: "localhost:3000"})
				if err != nil {
					t.Fatal(err)
				}
				publisher, _ := reviewPublisher(t, d, service, actor, member.ActorMembershipID, uint64(member.PolicyRevision), now)
				owner := companyTestPrincipal(t, d, newOIDCSession(t, d, now), now)
				connection := companyTestConnection(t, d, team.ID, owner, "approval", now)
				proof := OIDCIdentity{Issuer: connection.Issuer, Subject: actor, DisplayName: "Owner",
					AssertionDigest: sha256.Sum256([]byte("publisher-revocation-company")),
					AssertionExpiry: now.Add(time.Hour),
					TeamContexts: []oidc.TeamContext{{TeamID: team.ID, IdentityConnectionID: connection.ID,
						ConnectionRevision: connection.Revision, SourceID: connection.SourceID,
						Subject: "directory/" + actor, AuthenticatedAt: now.Unix()}}}
				proof, err = companyBindTestIntent(t, d, proof, now)
				if err != nil {
					t.Fatal(err)
				}
				session, err := d.CreateOIDCControlSession(t.Context(), "tunnels.example.test", proof, time.Hour, 24*time.Hour, now)
				if err != nil {
					t.Fatal(err)
				}
				principal := companyTestPrincipal(t, d, session, now)
				if principal.IdentityID != actor {
					t.Fatal("company session changed the managing identity")
				}
				if err := d.UpdateCompanyMembershipDecision(t.Context(), principal, team.ID, member.ActorMembershipID,
					CompanyMembershipDecision{PersonalAccountException: false}, now); err != nil {
					t.Fatal(err)
				}
				var editorDeadline time.Time
				if change == "expired-proof" {
					if err := d.pool.QueryRow(t.Context(), `UPDATE control.company_session_contexts
						SET expires_at=clock_timestamp()+interval '2 seconds' WHERE session_id=$1
						RETURNING expires_at`, principal.SessionID).Scan(&editorDeadline); err != nil {
						t.Fatal(err)
					}
				}
				ctx, cancel := context.WithTimeout(WithControlPrincipal(t.Context(), principal), 10*time.Second)
				defer cancel()
				if err := d.AuthorizePublisherManagement(ctx, team.ID, publisher.ID, actor); err != nil {
					t.Fatal("editor was not currently authorized before the publication wait", err)
				}
				caller, _ := openAuditAuthorityReader(t, servicePublicationFixture{database: d})
				gate, err := d.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackTestTransaction(t, gate)
				if err := controlstatedb.New(gate).LockServiceAuditClock(ctx,
					controlstatedb.LockServiceAuditClockParams{TeamID: text(team.ID)}); err != nil {
					t.Fatal(err)
				}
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
				waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), done)
				if change == "expired-proof" {
					// cross the fixed saved deadline only after observing
					// the publication wait. do not rewrite it during the call.
					timer := time.NewTimer(time.Until(editorDeadline))
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				} else {
					tag, err := gate.Exec(ctx, `UPDATE control.control_sessions
						SET revoked_at=CURRENT_TIMESTAMP,revoked_by=identity_id WHERE id=$1`, principal.SessionID)
					if err != nil || tag.RowsAffected() != 1 {
						t.Fatal("fixture did not revoke exactly one current editor session", tag.RowsAffected(), err)
					}
				}
				if err := gate.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err := awaitIntegrationResult(t, ctx, done); !failure.Only(err, ErrPublisherIdentity) {
					t.Fatal("revocation ignored the editor cutoff or hid an independent failure", err)
				}
				var changed bool
				if err := d.pool.QueryRow(ctx, `SELECT publisher.revoked_at IS NOT NULL OR grant_record.revoked_at IS NOT NULL
					FROM control.publisher_identities publisher JOIN control.publisher_grants grant_record
						ON grant_record.publisher_identity_id=publisher.id AND grant_record.id=$2
					WHERE publisher.id=$1`, publisher.ID, publisher.GrantID).Scan(&changed); err != nil || changed {
					t.Fatal("expired editor committed publisher or grant revocation", changed, err)
				}
				var audits int
				if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events
					WHERE publisher_identity_id=$1 AND event_type='publisher.revoke'`, publisher.ID).Scan(&audits); err != nil || audits != 0 {
					t.Fatal("rejected editor committed revocation audit", audits, err)
				}
				workers.Wait()
			})
		}
	}
}

func TestIntegrationPublisherRevocationParentWaitKeepsCallerDeadline(t *testing.T) {
	for _, kind := range []string{"identity", "grant"} {
		t.Run(kind, func(t *testing.T) {
			f := newServicePublicationFixture(t)
			actor := f.actor(t)
			caller, trace := openAuditAuthorityReader(t, f)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			gate, err := f.database.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			if err := lockServiceForRun(ctx, gate, f.service.ID); err != nil {
				t.Fatal(err)
			}
			// the caller, not a fast retry budget, bounds an ordinary parent
			// wait. keep the reader open until that original deadline expires.
			call, stop := context.WithTimeout(ctx, 500*time.Millisecond)
			defer stop()
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			done := make(chan error, 1)
			revoke := func(call context.Context) error {
				if kind == "identity" {
					return caller.RevokePublisherIdentity(call, f.service.TeamID, f.publisher.ID, actor, f.now)
				}
				return caller.RevokePublisherGrant(call, f.service.TeamID, f.publisher.ID, f.publisher.GrantID, actor, f.now)
			}
			workers.Go(func() { done <- revoke(call) })
			waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), done)
			err = awaitIntegrationResult(t, ctx, done)
			assertPublisherRevocationInterruption(t, err, context.DeadlineExceeded)
			if call.Err() != context.DeadlineExceeded || trace.begins.Load() != 1 {
				t.Fatal("ordinary parent waiting returned early or consumed inventory retries", call.Err(), trace.begins.Load())
			}
			var changed bool
			if err := f.database.pool.QueryRow(ctx, `SELECT
				EXISTS(SELECT 1 FROM control.publisher_identities WHERE id=$1 AND revoked_at IS NOT NULL)
				OR EXISTS(SELECT 1 FROM control.publisher_grants WHERE id=$2 AND revoked_at IS NOT NULL)
				OR EXISTS(SELECT 1 FROM control.service_audit_events WHERE publisher_identity_id=$1 AND event_type='publisher.revoke')`,
				f.publisher.ID, f.publisher.GrantID).Scan(&changed); err != nil || changed {
				t.Fatal("expired parent wait committed partial revocation", changed, err)
			}
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := caller.AuthorizeConnectorPeerWatch(ctx, f.service.ID, f.run.RunID,
				f.run.RunNumber, f.run.Token, f.now); err != nil {
				t.Fatal("expired parent wait disabled its publisher", err)
			}
			if err := revoke(ctx); err != nil {
				t.Fatal("expired parent wait retained locks or admission", err)
			}
			workers.Wait()
		})
	}
}
