package state

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/failure"
)

// reproduce #109's deployment writer protocol with its unchanged helpers.
// this checks lock compatibility, not an actual previous serving binary.
func stagePreviousDeploymentRevocation(ctx context.Context, f deploymentRevocationRunFixture) (_ pgx.Tx, retErr error) {
	d := f.database
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			rollback(ctx, tx, "previous deployment revocation", &retErr)()
		}
	}()
	access, _, err := d.lockDeploymentAccess(ctx, tx, f.scope, f.now, deploymentMutation)
	if err != nil {
		return nil, err
	}
	q := controlstatedb.New(tx)
	deployment, err := q.LockDeployment(ctx, controlstatedb.LockDeploymentParams{
		TeamID: f.scope.TeamID, ProjectKey: f.scope.ProjectKey, Selector: f.replica.member.DeploymentID})
	if err != nil {
		return nil, err
	}
	if !access.deploymentAllowed(deployment.ID) {
		return nil, ErrDeploymentNotFound
	}
	publisher := f.replica.member.PublisherIdentityID
	if err := access.publisherAllowed(ctx, q, publisher); err != nil {
		return nil, err
	}
	if _, err := q.GetDeploymentPublisherStatus(ctx,
		controlstatedb.GetDeploymentPublisherStatusParams{DeploymentID: deployment.ID, PublisherID: publisher}); err != nil {
		return nil, err
	}
	if err := access.setAuditActor(ctx, tx); err != nil {
		return nil, err
	}
	if err := lockPublisherPublications(ctx, tx, f.scope.TeamID, publisher, ""); err != nil {
		return nil, err
	}
	if err := d.lockDeploymentMutation(ctx, tx, access); err != nil {
		return nil, err
	}
	person, _ := access.auditActor()
	if err := revokePublisherIdentity(ctx, tx, q, f.scope.TeamID, publisher, person, f.now); err != nil {
		return nil, err
	}
	return tx, nil
}

func TestIntegrationDeploymentPublisherRevocationExcludesPreviousWriter(t *testing.T) {
	for _, machine := range []bool{false, true} {
		for _, order := range []string{"previous-commit", "previous-rollback", "current-first"} {
			t.Run(fmt.Sprintf("machine=%t/%s", machine, order), func(t *testing.T) {
				f := newDeploymentRevocationRunFixture(t, machine)
				d := f.database
				caller, trace := openAuditAuthorityReader(t, servicePublicationFixture{database: d})
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				workers := newIntegrationWorkers(t, cancel)
				defer workers.stop()
				done := make(chan error, 1)
				startCurrent := func() {
					workers.Go(func() {
						done <- caller.RevokeDeploymentPublisher(ctx, f.scope, f.replica.member.DeploymentID,
							f.replica.member.PublisherIdentityID, f.now)
					})
				}
				if order == "current-first" {
					gate, err := d.pool.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer rollbackTestTransaction(t, gate)
					if err := controlstatedb.New(gate).LockServiceAuditClock(ctx,
						controlstatedb.LockServiceAuditClockParams{TeamID: text(f.scope.TeamID)}); err != nil {
						t.Fatal(err)
					}
					startCurrent()
					pid := waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), done)
					previous := make(chan error, 1)
					workers.Go(func() {
						tx, err := stagePreviousDeploymentRevocation(ctx, f)
						if err == nil {
							err = tx.Commit(ctx)
							if err != nil {
								rollback(ctx, tx, "previous deployment revocation commit", &err)()
							}
						}
						previous <- err
					})
					waitForPostgresBlock(t, ctx, d, pid, previous)
					if err := gate.Commit(ctx); err != nil {
						t.Fatal(err)
					}
					if err := awaitIntegrationResult(t, ctx, previous); err != nil {
						t.Fatal("previous writer did not resume after current revocation", err)
					}
				} else {
					previous, err := stagePreviousDeploymentRevocation(ctx, f)
					if err != nil {
						t.Fatal(err)
					}
					defer rollbackTestTransaction(t, previous)
					startCurrent()
					waitForPostgresBlock(t, ctx, d, int32(previous.Conn().PgConn().PID()), done)
					if order == "previous-commit" {
						err = previous.Commit(ctx)
					} else {
						err = previous.Rollback(ctx)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := awaitIntegrationResult(t, ctx, done); err != nil {
					t.Fatal("current deployment revocation did not resume after previous writer", err)
				}
				if trace.begins.Load() != 1 {
					t.Fatal("ordinary authority waits consumed inventory retries", trace.begins.Load())
				}
				if err := caller.AuthorizeConnectorPeerWatch(ctx, f.run.ServiceID, f.run.RunID,
					f.run.RunNumber, f.run.Token, f.now); !failure.Only(err, ErrServiceAccess) {
					t.Fatal("overlapping writers retained affected service-run authority", err)
				}
				if _, err := caller.GetDeploymentPublisherAssignments(ctx, f.replica.lease.AccessToken,
					f.now); !failure.Only(err, ErrDeploymentPublisher) {
					t.Fatal("overlapping writers retained the deployment lease", err)
				}
				workers.Wait()
			})
		}
	}
}
