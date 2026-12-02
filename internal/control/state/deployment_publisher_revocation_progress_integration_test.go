package state

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/security/publisherproof"
)

func TestIntegrationDeploymentPublisherRevocationAllowsSiblingRunProgress(t *testing.T) {
	for _, manager := range []string{"person", "publisher"} {
		t.Run(manager, func(t *testing.T) {
			reporting := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
			d, now, actor := reporting.database, reporting.now, reporting.actor(t)
			project := appliedProjectRequest(t, d, now)
			project.TeamID, project.ActorID, project.ProjectKey = reporting.service.TeamID, actor, "revocation-progress"
			project = selectedProjectRequest(project, "production")
			if _, err := d.ApplyProjectConfiguration(t.Context(), project); err != nil {
				t.Fatal(err)
			}
			scope := DeploymentScope{TeamID: project.TeamID, ProjectKey: project.ProjectKey, ActorID: actor}
			enrollment, err := d.CreateDeploymentPublisherEnrollment(t.Context(), CreateDeploymentPublisherEnrollmentRequest{
				DeploymentScope: scope, Selector: "production", Services: []string{"web"},
				IdempotencyKey: "revocation-progress", MaxMembers: 1, Lifetime: time.Hour, Now: now,
			})
			if err != nil {
				t.Fatal(err)
			}
			replica := enrollAppliedDeployment(t, d, project, enrollment, now)
			if len(replica.assignments.Services) != 1 {
				t.Fatal("fixture did not capture exactly one target service")
			}
			assignment := replica.assignments.Services[0]
			access := deploymentAssignmentAccess(t, d, replica, assignment, now)
			service, err := d.GetService(t.Context(), assignment.ServiceID, actor)
			if err != nil {
				t.Fatal(err)
			}
			target := servicePublicationFixture{database: d, now: now, service: service,
				publisher: access.PublisherIdentity, leases: reporting.leases}
			target.start(t, "deployment-revocation-target", now)
			target = readyPublisherAuditFixture(t, target)
			sibling := reporting.sibling(t, "deployment-revocation-sibling", now)
			sibling.start(t, "continuing", now)
			sibling = readyPublisherAuditFixture(t, sibling)
			continuing := []servicePublicationFixture{sibling}
			if manager == "publisher" {
				request, private := managementRegistration(t, scope, now)
				request.Permissions = map[string][]string{"manage": {"web"}}
				credential, err := d.RegisterDeploymentCredential(t.Context(), request)
				if err != nil {
					t.Fatal(err)
				}
				management := managementAccess(t, d, credential, private, now)
				scope.ActorID, scope.AccessToken = "untrusted-actor", management.Token
				managerService, err := d.CreateServiceAt(t.Context(), project.TeamID, actor, "manager-live", "manager-live",
					ServicePlacement{}, now, ServiceMetadata{}, &ProjectServiceConfiguration{Target: "localhost:3000"})
				if err != nil {
					t.Fatal(err)
				}
				member, err := controlstatedb.New(d.pool).GetTeamActorContext(t.Context(),
					controlstatedb.GetTeamActorContextParams{TeamID: project.TeamID, IdentityID: actor})
				if err != nil {
					t.Fatal(err)
				}
				grant, err := d.CreatePublisherGrant(t.Context(), CreatePublisherGrantRequest{
					PublisherIdentityID: credential.ClientID,
					Scope:               PublisherScope{TeamID: project.TeamID, Kind: "service", ServiceID: managerService.ID},
					EditorID:            actor, EditorMembershipID: member.ActorMembershipID,
					PolicyRevision: uint64(member.PolicyRevision), Now: now,
				})
				if err != nil {
					t.Fatal(err)
				}
				proof, err := publisherproof.Sign(credential.ClientID, credential.KeyID, grant, publisherTestAudience, private, now)
				if err != nil {
					t.Fatal(err)
				}
				publication, err := d.ExchangePublisherAssertion(t.Context(), credential.ClientID, grant, publisherTestAudience, proof, "", now)
				if err != nil {
					t.Fatal(err)
				}
				managerRun := servicePublicationFixture{database: d, now: now, service: managerService,
					publisher: publication.PublisherIdentity, leases: reporting.leases}
				managerRun.start(t, "manager-independent-publication", now)
				continuing = append(continuing, readyPublisherAuditFixture(t, managerRun))
			}
			caller, _ := openAuditAuthorityReader(t, reporting)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			gate, err := d.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			if err := controlstatedb.New(gate).LockServiceAuditClock(ctx,
				controlstatedb.LockServiceAuditClockParams{TeamID: text(project.TeamID)}); err != nil {
				t.Fatal(err)
			}
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			report := publisherAuditReport(t, reporting, now)
			audited := make(chan error, 1)
			var result ServiceObservationResult
			workers.Go(func() {
				var err error
				result, err = caller.IngestServiceRunObservations(ctx, report.ServiceID, report.RunID,
					report.Token, report.RunNumber, report.Batch, now)
				audited <- err
			})
			gatePID := int32(gate.Conn().PgConn().PID())
			auditPID := waitForPostgresBlock(t, ctx, d, gatePID, audited)
			revoked := make(chan error, 1)
			workers.Go(func() {
				revoked <- caller.RevokeDeploymentPublisher(ctx, scope, enrollment.DeploymentID,
					replica.member.PublisherIdentityID, now)
			})
			revokePID := waitForSiblingRevocationBlock(t, ctx, d, gatePID, auditPID, revoked)
			for _, live := range continuing {
				for _, operation := range []string{"renew", "policy"} {
					progress := make(chan error, 1)
					workers.Go(func() {
						if operation == "renew" {
							_, err := caller.HeartbeatServiceRun(ctx, live.service.ID, live.run.RunID,
								live.run.Token, now.Add(time.Second), ServiceRunHealth{Healthy: true, StreamCapacity: 64})
							progress <- err
						} else {
							progress <- caller.AuthorizeConnectorPeerWatch(ctx, live.service.ID, live.run.RunID,
								live.run.RunNumber, live.run.Token, now)
						}
					})
					if blocked := observePublisherVisitorPolicyProgress(t, ctx, d, revokePID, progress); blocked != "" {
						t.Fatalf("deployment publisher revocation queued unrelated service %s %s: %s", live.service.Name, operation, blocked)
					}
				}
			}
			select {
			case err := <-revoked:
				t.Fatal("deployment revocation acknowledged before audit publication", err)
			default:
			}
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := awaitIntegrationResult(t, ctx, audited); err != nil || result.Accepted != 1 {
				t.Fatal("report lost its committed acknowledgement", result, err)
			}
			if err := awaitIntegrationResult(t, ctx, revoked); err != nil {
				t.Fatal("deployment revocation failed after its audit wait", err)
			}
			if _, err := caller.GetDeploymentPublisherAssignments(ctx, replica.lease.AccessToken, now); !errors.Is(err, ErrDeploymentPublisher) {
				t.Fatal("deployment revocation retained its publisher lease", err)
			}
			if err := caller.AuthorizeConnectorPeerWatch(ctx, target.service.ID, target.run.RunID,
				target.run.RunNumber, target.run.Token, now); !errors.Is(err, ErrServiceAccess) {
				t.Fatal("deployment revocation retained target run authority", err)
			}
			for _, live := range continuing {
				if err := caller.AuthorizeConnectorPeerWatch(ctx, live.service.ID, live.run.RunID,
					live.run.RunNumber, live.run.Token, now); err != nil {
					t.Fatal("deployment revocation changed independent publisher authority", live.service.Name, err)
				}
			}
			if scope.AccessToken != "" {
				if _, err := caller.AuthenticatePublisherAccess(ctx, scope.AccessToken, "", now); err != nil {
					t.Fatal("deployment revocation changed its manager's credential", err)
				}
			}
			workers.Wait()
		})
	}
}
