package state

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

func TestIntegrationDeploymentPublisherRevocationOrdersManagerAndTargetFences(t *testing.T) {
	d, now := newControlStateIntegrationDatabase(t, "deployment_revocation_fences")
	_, setup := deploymentPublisherRequest(t, d, now)
	credentials := make([]DeploymentCredential, 2)
	for index := range credentials {
		request, _ := managementRegistration(t, setup.DeploymentScope, now)
		request.IdempotencyKey = fmt.Sprintf("fence-manager-%d", index)
		credential, err := d.RegisterDeploymentCredential(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		credentials[index] = credential
	}
	if credentials[0].ClientID > credentials[1].ClientID {
		credentials[0], credentials[1] = credentials[1], credentials[0]
	}
	caller, _ := openAuditAuthorityReader(t, servicePublicationFixture{database: d})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if _, err := controlstatedb.New(gate).LockLocalTeamForSession(ctx, setup.TeamID); err != nil {
		t.Fatal(err)
	}
	if _, err := controlstatedb.New(gate).LockPublisherIdentity(ctx, credentials[0].ClientID); err != nil {
		t.Fatal(err)
	}
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	first, second := make(chan error, 1), make(chan error, 1)
	lock := func(manager, target DeploymentCredential) (retErr error) {
		tx, err := caller.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer rollback(ctx, tx, "deployment revocation fence proof", &retErr)()
		if _, err := controlstatedb.New(tx).LockLocalTeamForSession(ctx, setup.TeamID); err != nil {
			return err
		}
		access := deploymentAccess{scope: setup.DeploymentScope, mode: deploymentRead,
			principalID: manager.ClientID, grantID: manager.GrantID}
		if err := lockDeploymentRevocationPublishers(ctx, tx, access, target.ClientID); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	// exercise only the fence owner with real identities/grants. this is not
	// a claim that these management identities are enrolled deployment members.
	workers.Go(func() { first <- lock(credentials[0], credentials[1]) })
	gatePID := int32(gate.Conn().PgConn().PID())
	firstPID := waitForPostgresBlock(t, ctx, d, gatePID, first)
	workers.Go(func() { second <- lock(credentials[1], credentials[0]) })
	waitForSiblingRevocationBlock(t, ctx, d, gatePID, firstPID, second)
	// both directions must queue at the lower identity before touching the
	// higher one, even when that higher identity is the first caller's target.
	check, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, check)
	if _, err := check.Exec(ctx, `SELECT id FROM control.publisher_identities WHERE id=$1 FOR UPDATE NOWAIT`,
		credentials[1].ClientID); err != nil {
		t.Fatal("revocation took its target before the globally earlier manager fence", err)
	}
	if err := check.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, done := range []<-chan error{first, second} {
		if err := awaitIntegrationResult(t, ctx, done); err != nil {
			t.Fatal("ordered shared-manager/exclusive-target fences did not settle", err)
		}
	}
	workers.Wait()
}
