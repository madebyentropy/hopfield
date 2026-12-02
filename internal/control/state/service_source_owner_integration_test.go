package state

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

// the new writer guard rejects ownership corruption. retain the independent
// reader checks by installing that historical fixture state with only this guard
// disabled, then restore the guard before any application operation can run.
func corruptTestNamespaceMembership(t *testing.T, d *Database, hostname, member string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const update = `UPDATE control.service_namespace_claims SET membership_id=$2 WHERE namespace=$1`
	_, err := d.pool.Exec(ctx, update, hostname, member)
	var guard *pgconn.PgError
	if !errors.As(err, &guard) || guard.Code != "23505" || guard.Message != "service namespace overlaps another retained owner" {
		t.Fatal("namespace writer guard accepted ownership corruption or failed independently", err)
	}
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, tx)
	writeCorruptTestNamespaceMembership(t, ctx, tx, hostname, member)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func writeCorruptTestNamespaceMembership(t *testing.T, ctx context.Context, tx pgx.Tx, hostname, member string) {
	t.Helper()
	if _, err := tx.Exec(ctx, `ALTER TABLE control.service_namespace_claims DISABLE TRIGGER guard_service_namespace_claim`); err != nil {
		t.Fatal(err)
	}
	if tag, err := tx.Exec(ctx, `UPDATE control.service_namespace_claims SET membership_id=$2 WHERE namespace=$1`,
		hostname, member); err != nil || tag.RowsAffected() != 1 {
		t.Fatal("fixture did not change exactly one namespace owner", tag.RowsAffected(), err)
	}
	if _, err := tx.Exec(ctx, `ALTER TABLE control.service_namespace_claims ENABLE TRIGGER guard_service_namespace_claim`); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationServiceSourceOwnershipSurvivesDeletionWithoutReassignment(t *testing.T) {
	f := newServiceManagementFixture(t)
	ctx := t.Context()
	if err := f.d.DeleteService(ctx, f.local.ID, f.member.IdentityID, ServiceDeleteConditions{Unconditional: true}, f.now); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`UPDATE control.service_source_owners SET membership_id=$2 WHERE service_id=$1`,
		`DELETE FROM control.service_source_owners WHERE service_id=$1 AND membership_id<>$2`,
	} {
		_, err := f.d.pool.Exec(ctx, query, f.local.ID, f.unrelated.ID)
		var databaseError *pgconn.PgError
		if !errors.As(err, &databaseError) || databaseError.Code != "P0001" || databaseError.Message != "service source ownership is immutable" {
			t.Fatal("deleted service ownership could be reassigned or erased", err)
		}
	}
}

func TestIntegrationServiceSourceOwnershipSurvivesLocalBindingHandoff(t *testing.T) {
	f := newServiceManagementFixture(t)
	ctx := t.Context()
	fingerprint := strings.Repeat("a", 64)
	request := RealizeLocalProjectServiceRequest{TeamID: f.team, ActorID: f.member.IdentityID,
		ProjectKey: "local-" + fingerprint[:48], SourceFingerprint: fingerprint, Service: "api", WorktreeKey: "checkout",
		Configuration: ProjectServiceConfiguration{Target: "app", Ephemeral: true}, Now: f.now}
	first, err := f.d.RealizeLocalProjectService(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	request.Now = f.now.Add(ephemeralServiceGracePeriod)
	if _, err := f.d.expireServices(ctx, request.Now); err != nil {
		t.Fatal(err)
	}
	replacement, err := f.d.RealizeLocalProjectService(ctx, request)
	if err != nil || replacement.ServiceID == first.ServiceID || replacement.Hostname != first.Hostname {
		t.Fatal("local binding handoff failed", replacement, err)
	}
	var retainedBindings int
	if err := f.d.pool.QueryRow(ctx, `SELECT
	    (SELECT count(*) FROM control.local_project_services WHERE service_id=$1)
	    + (SELECT count(*) FROM control.service_endpoints WHERE service_id=$1)`, first.ServiceID).Scan(&retainedBindings); err != nil || retainedBindings != 0 {
		t.Fatal("local binding handoff retained mutable receipts", retainedBindings, err)
	}
	tx, err := f.d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, tx)
	row, err := controlstatedb.New(tx).LockService(ctx, first.ServiceID)
	if err != nil {
		t.Fatal(err)
	}
	member, err := serviceMembershipForActor(ctx, tx, f.team, f.member.IdentityID, request.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := requireStoredServiceManagement(ctx, tx, row, member, true); err != nil {
		t.Fatal("binding replacement erased retained management authority", err)
	}
	if err := requireServiceManagement(ctx, tx, row, member); !errors.Is(err, ErrServiceAccess) {
		t.Fatal("retained receipt revived ordinary management of a tombstone", err)
	}
}
