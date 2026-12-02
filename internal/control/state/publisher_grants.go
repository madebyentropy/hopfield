package state

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/observability"
)

func (d *Database) CreatePublisherGrant(ctx context.Context, r CreatePublisherGrantRequest) (result string, retErr error) {
	clock := newAuthorizationClock(r.Now)
	if r.ExpiresAt != nil && !r.ExpiresAt.After(r.Now) {
		return "", ErrPublisherIdentity
	}
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer rollback(ctx, tx, "create publisher grant", &retErr)()
	q := controlstatedb.New(tx)
	resolved, err := d.authorizePublisherScope(ctx, tx, q, r.Scope, r.EditorID, r.EditorMembershipID, r.PolicyRevision, r.Protocols, false)
	if err != nil {
		return "", err
	}
	s := resolved.publisherScope()
	i, err := q.LockPublisherIdentity(ctx, r.PublisherIdentityID)
	if err != nil {
		return "", publisherLookupError(err, ErrPublisherIdentity)
	}
	if i.TeamID.String != s.TeamID || i.RevokedAt.Valid || i.Kind == "guest" {
		return "", ErrPublisherIdentity
	}
	if i.Ownership == "team" {
		if s.Kind == "namespace" && s.NamespaceScope != NamespaceScopeShared {
			return "", ErrPublisherIdentity
		}
	}
	if i.Ownership != "member" || i.OwnerMembershipID.String != r.EditorMembershipID {
		m, err := q.GetTeamActorContext(ctx, controlstatedb.GetTeamActorContextParams{TeamID: s.TeamID, IdentityID: r.EditorID})
		if err != nil {
			return "", err
		}
		if m.ActorRole != "admin" && m.ActorRole != "owner" {
			return "", ErrPublisherIdentity
		}
	}
	if err = rejectDeploymentPublisherGrantMutation(ctx, tx, i.ID); err != nil {
		return "", err
	}
	g, err := insertPublisherGrant(ctx, q, i.ID, r.EditorID, resolved, r.ExpiresAt, r.Now)
	if err != nil {
		return "", err
	}
	return g.ID, commitPublisherScope(ctx, tx, r.Scope, r.EditorID, r.EditorMembershipID, r.PolicyRevision, clock, r.ExpiresAt)
}

func (d *Database) RevokePublisherIdentity(ctx context.Context, team, id, editor string, now time.Time) (retErr error) {
	ctx, finish := d.observeOperation(ctx, observability.OpRevokePublisherIdentity)
	defer func() { finish(retErr) }()
	if !validStateText(editor) {
		return ErrPublisherIdentity
	}
	release, err := d.admitPublication(ctx, observability.ControlAdmissionRevoke, "publisher", id)
	if err != nil {
		return err
	}
	defer release()
	return retryPublisherRevocation(ctx, func() error {
		return d.revokePublisherIdentityAttempt(ctx, team, id, editor, now)
	})
}

func (d *Database) revokePublisherIdentityAttempt(ctx context.Context, team, id, editor string, now time.Time) (retErr error) {
	tx, err := d.poolFor(finalizationDatabaseWork).Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(ctx, tx, "revoke publisher identity", &retErr)()
	if err = SetServiceAuditActor(ctx, tx, editor); err != nil {
		return err
	}
	q := controlstatedb.New(tx)
	if _, err := q.LockLocalTeamForSession(ctx, team); err != nil {
		return publisherLookupError(err, ErrPublisherIdentity)
	}
	parents, err := publisherRevocationParents(ctx, tx, team, id, "", true)
	if err != nil {
		return err
	}
	if err := authorizePublisherManagement(ctx, q, team, id, editor); err != nil {
		return err
	}
	if current, err := publisherRevocationParents(ctx, tx, team, id, "", false); err != nil {
		return err
	} else if current != parents {
		return errPublisherRevocationInventoryChanged
	}
	if err = revokePublisherIdentity(ctx, tx, q, team, id, editor, now); err != nil {
		return err
	}
	if err := q.FlushChangePublications(ctx); err != nil {
		return err
	}
	if err := authorizePublisherManagement(ctx, q, team, id, editor); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// callers authorize under the team guard and lock all publication parents first.
// deployment and general management share the same retirement and audit operation.
func revokePublisherIdentity(ctx context.Context, tx pgx.Tx, q *controlstatedb.Queries, team, id, editor string, now time.Time) error {
	if err := closePublisherServiceRuns(ctx, tx, q, id, "", now); err != nil {
		return err
	}
	n, err := q.RevokePublisherIdentity(ctx, controlstatedb.RevokePublisherIdentityParams{ID: id, TeamID: text(team), Now: timestamptz(now)})
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrPublisherIdentity
	}
	if err = recordDeploymentPublisherIdentityRevocation(ctx, tx, id, editor, now); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE control.publisher_grants SET revoked_at=COALESCE(revoked_at,$2) WHERE publisher_identity_id=$1`, id, now); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `DELETE FROM control.deployment_publisher_leases WHERE publisher_identity_id=$1`, id)
	return err
}
func (d *Database) RevokePublisherGrant(ctx context.Context, team, id, grant, editor string, now time.Time) (retErr error) {
	if !validStateText(editor) {
		return ErrPublisherIdentity
	}
	release, err := d.admitPublication(ctx, observability.ControlAdmissionRevoke, "publisher", id)
	if err != nil {
		return err
	}
	defer release()
	return retryPublisherRevocation(ctx, func() error {
		return d.revokePublisherGrantAttempt(ctx, team, id, grant, editor, now)
	})
}

func (d *Database) revokePublisherGrantAttempt(ctx context.Context, team, id, grant, editor string, now time.Time) (retErr error) {
	tx, err := d.poolFor(finalizationDatabaseWork).Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(ctx, tx, "revoke publisher grant", &retErr)()
	if err = SetServiceAuditActor(ctx, tx, editor); err != nil {
		return err
	}
	q := controlstatedb.New(tx)
	if _, err := q.LockLocalTeamForSession(ctx, team); err != nil {
		return publisherLookupError(err, ErrPublisherIdentity)
	}
	parents, err := publisherRevocationParents(ctx, tx, team, id, grant, true)
	if err != nil {
		return err
	}
	if err := authorizePublisherManagement(ctx, q, team, id, editor); err != nil {
		return err
	}
	if current, err := publisherRevocationParents(ctx, tx, team, id, grant, false); err != nil {
		return err
	} else if current != parents {
		return errPublisherRevocationInventoryChanged
	}
	_, err = q.GetPublisherGrant(ctx, controlstatedb.GetPublisherGrantParams{ID: grant, PublisherIdentityID: id})
	if err != nil {
		return publisherLookupError(err, ErrPublisherIdentity)
	}
	if err = rejectProjectManagedGrant(ctx, tx, grant); err != nil {
		return err
	}
	if err = closePublisherServiceRuns(ctx, tx, q, id, grant, now); err != nil {
		return err
	}
	n, err := q.RevokePublisherGrant(ctx, controlstatedb.RevokePublisherGrantParams{ID: grant, PublisherIdentityID: id, Now: timestamptz(now)})
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrPublisherIdentity
	}
	if err := q.FlushChangePublications(ctx); err != nil {
		return err
	}
	if err := authorizePublisherManagement(ctx, q, team, id, editor); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
