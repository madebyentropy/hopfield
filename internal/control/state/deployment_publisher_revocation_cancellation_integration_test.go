package state

import (
	"context"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

type deploymentRevocationRunFixture struct {
	database  *Database
	directURL string
	now       time.Time
	scope     DeploymentScope
	replica   enrolledDeploymentReplica
	run       ServiceRunState
}

func newDeploymentRevocationRunFixture(t *testing.T, machine bool, services ...string) deploymentRevocationRunFixture {
	t.Helper()
	return newDeploymentRevocationRunFixtureForTeam(t, machine, false, services...)
}

func newDeploymentRevocationRunFixtureForTeam(t *testing.T, machine, organization bool, services ...string) deploymentRevocationRunFixture {
	t.Helper()
	d, directURL, now := newControlStateIntegrationDatabaseWithURL(t, "deployment_revocation")
	publishRunPrerequisitesInDatabase(t, d, now, nil)
	project, setup := deploymentPublisherRequest(t, d, now)
	if organization {
		team, err := d.CreateTeam(t.Context(), authorityTeamRequest(project.ActorID), now)
		if err != nil {
			t.Fatal(err)
		}
		project.TeamID, project.ExpectedRevision = team.ID, 0
		if _, err := d.ApplyProjectConfiguration(t.Context(), project); err != nil {
			t.Fatal(err)
		}
		setup.TeamID = team.ID
	}
	if len(services) != 0 {
		setup.Services = services
	}
	enrollment, err := d.CreateDeploymentPublisherEnrollment(t.Context(), setup)
	if err != nil {
		t.Fatal(err)
	}
	replica := enrollAppliedDeployment(t, d, project, enrollment, now)
	if len(replica.assignments.Services) != len(setup.Services) {
		t.Fatal("fixture did not capture its exact service approval")
	}
	var assignment DeploymentPublisherServiceAssignment
	for _, selected := range replica.assignments.Services {
		if selected.Service == "db" {
			assignment = selected
		}
	}
	if assignment.ServiceID == "" {
		t.Fatal("fixture requires db authority for its initial run")
	}
	access := deploymentAssignmentAccess(t, d, replica, assignment, now)
	prepared, err := d.PrepareServiceRun(t.Context(), assignment.ServiceID, access.PublisherIdentity, "revocation",
		now, ServiceRunRequest{Metadata: ServiceMetadata{Protocol: assignment.Configuration.Protocol, PublisherPool: true, TrustRevision: assignment.TrustRevision}})
	if err != nil {
		t.Fatal(err)
	}
	run, err := d.StartServiceRun(t.Context(), assignment.ServiceID, prepared.RunID, prepared.RunNumber, access.PublisherIdentity, now)
	if err != nil {
		t.Fatal(err)
	}
	scope := setup.DeploymentScope
	if machine {
		request, private := managementRegistration(t, scope, now)
		request.Permissions = map[string][]string{"manage": setup.Services}
		credential, err := d.RegisterDeploymentCredential(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		management := managementAccess(t, d, credential, private, now)
		scope.ActorID, scope.AccessToken = "untrusted-actor", management.Token
	}
	return deploymentRevocationRunFixture{database: d, directURL: directURL, now: now, scope: scope, replica: replica, run: run}
}

func snapshotDeploymentRevocation(t *testing.T, ctx context.Context, d *Database, publisher string) string {
	t.Helper()
	var result string
	if err := d.pool.QueryRow(ctx, `SELECT jsonb_build_array(
		(SELECT to_jsonb(publisher) FROM control.publisher_identities publisher WHERE id=$1),
		(SELECT jsonb_agg(grant_record ORDER BY id) FROM control.publisher_grants grant_record WHERE publisher_identity_id=$1),
		(SELECT jsonb_agg(run ORDER BY id) FROM control.service_runs run WHERE publisher_identity_id=$1),
		(SELECT jsonb_agg(slot ORDER BY publisher_connection_id) FROM control.service_connection_slots slot
			WHERE service_run_id IN(SELECT id FROM control.service_runs WHERE publisher_identity_id=$1)),
		(SELECT jsonb_agg(lease ORDER BY token_digest) FROM control.deployment_publisher_leases lease WHERE publisher_identity_id=$1),
		(SELECT jsonb_agg(event ORDER BY id) FROM control.service_audit_events event WHERE publisher_identity_id=$1))::text`,
		publisher).Scan(&result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestIntegrationDeploymentPublisherRevocationCancellationDuringPublication(t *testing.T) {
	for _, manager := range []string{"person", "publisher"} {
		for _, completion := range []string{"cancel", "deadline"} {
			t.Run(manager+"/"+completion, func(t *testing.T) {
				f := newDeploymentRevocationRunFixture(t, manager == "publisher")
				d := f.database
				caller, _ := openAuditAuthorityReader(t, servicePublicationFixture{database: d})
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				before := snapshotDeploymentRevocation(t, ctx, d, f.replica.member.PublisherIdentityID)
				gate, err := d.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackTestTransaction(t, gate)
				if err := controlstatedb.New(gate).LockServiceAuditClock(ctx,
					controlstatedb.LockServiceAuditClockParams{TeamID: text(f.scope.TeamID)}); err != nil {
					t.Fatal(err)
				}
				call, stop := context.WithCancel(ctx)
				if completion == "deadline" {
					stop()
					call, stop = context.WithTimeout(ctx, 500*time.Millisecond)
				}
				defer stop()
				workers := newIntegrationWorkers(t, cancel)
				defer workers.stop()
				revoke := func(call context.Context) error {
					return caller.RevokeDeploymentPublisher(call, f.scope, f.replica.member.DeploymentID,
						f.replica.member.PublisherIdentityID, f.now)
				}
				done := make(chan error, 1)
				workers.Go(func() { done <- revoke(call) })
				waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), done)
				cause := context.DeadlineExceeded
				if completion == "cancel" {
					cause = context.Canceled
					stop()
				}
				assertPublisherRevocationInterruption(t, awaitIntegrationResult(t, ctx, done), cause)
				if after := snapshotDeploymentRevocation(t, ctx, d, f.replica.member.PublisherIdentityID); after != before {
					t.Fatal("interrupted deployment revocation changed saved identity, grant, run, slot, lease, or audit facts")
				}
				if err := caller.AuthorizeConnectorPeerWatch(ctx, f.run.ServiceID, f.run.RunID,
					f.run.RunNumber, f.run.Token, f.now); err != nil {
					t.Fatal("interrupted deployment revocation leaked locks or disabled its run", err)
				}
				if err := gate.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err := revoke(ctx); err != nil {
					t.Fatal("interrupted deployment revocation retained admission or locks", err)
				}
				workers.Wait()
			})
		}
	}
}
