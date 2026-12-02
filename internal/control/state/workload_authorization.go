package state

import (
	"context"
	"crypto/sha256"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/observability"
)

// authorizationClock keeps the entry-time issuance budget separate from current
// authority checks. elapsed database waits spend that budget on the same clock.
type authorizationClock struct{ entered, started time.Time }

func newAuthorizationClock(now time.Time) authorizationClock {
	return authorizationClock{entered: now, started: time.Now()}
}

func (c authorizationClock) current() time.Time { return c.entered.Add(time.Since(c.started)) }

// workloadAuthority retains the original proof deadlines across every later
// wait. admission callers acquire service/run parents before locking the session;
// renewal and listing never acquire a service parent afterward.
type workloadAuthority struct {
	ID                                           string
	PublicKey                                    []byte
	LeaseExpiresAt, IdentityExpiresAt, CheckedAt time.Time
	ExpiresAt                                    *time.Time
}

func (source workloadAuthority) liveAt(now time.Time) bool {
	return source.LeaseExpiresAt.After(now) && source.IdentityExpiresAt.After(now) &&
		(source.ExpiresAt == nil || source.ExpiresAt.After(now))
}

// authentication never creates a ControlPrincipal. apply takes project/service
// parents before changing the session and its captured service rights.
func lockWorkloadCredential(ctx context.Context, tx pgx.Tx, credential, expectedTeam string, clock authorizationClock) (source workloadAuthority, err error) {
	if len(credential) < 5 || len(credential) > 256 || credential[:4] != "wlc_" {
		return source, ErrWorkloadDenied
	}
	digest := sha256.Sum256([]byte(credential))
	var team string
	err = tx.QueryRow(ctx, `SELECT id,team_id FROM control.workload_sessions WHERE credential_digest=$1`, digest[:]).Scan(&source.ID, &team)
	if err != nil {
		return workloadAuthority{}, publisherLookupError(err, ErrWorkloadDenied)
	}
	// a service caller already owns its team's authority. reject a foreign
	// credential before attempting another team's guard and reversing team order.
	if expectedTeam != "" && team != expectedTeam {
		return workloadAuthority{}, ErrWorkloadDenied
	}
	if _, err = controlstatedb.New(tx).LockLocalTeamForSession(ctx, team); err != nil {
		return workloadAuthority{}, publisherLookupError(err, ErrWorkloadDenied)
	}
	var created, renewed time.Time
	var revoked bool
	var run, attempt, check string
	err = tx.QueryRow(ctx, `SELECT public_key,created_at,renewed_at,lease_expires_at,expires_at,identity_expires_at,revoked_at IS NOT NULL,
	    COALESCE(run_id,''),COALESCE(run_attempt,''),COALESCE(check_run_id,'')
	    FROM control.workload_sessions WHERE id=$1 AND credential_digest=$2 FOR UPDATE`, source.ID, digest[:]).
		Scan(&source.PublicKey, &created, &renewed, &source.LeaseExpiresAt, &source.ExpiresAt, &source.IdentityExpiresAt, &revoked, &run, &attempt, &check)
	if err != nil {
		return workloadAuthority{}, publisherLookupError(err, ErrWorkloadDenied)
	}
	source.CheckedAt = clock.current()
	if revoked || source.CheckedAt.Before(created) || source.CheckedAt.Before(renewed) ||
		!source.LeaseExpiresAt.After(source.CheckedAt) || !source.IdentityExpiresAt.After(source.CheckedAt) || source.ExpiresAt != nil && !source.ExpiresAt.After(source.CheckedAt) {
		return workloadAuthority{}, ErrWorkloadDenied
	}
	observability.WorkloadExecution(ctx, source.ID, run, attempt, check)
	return source, nil
}
