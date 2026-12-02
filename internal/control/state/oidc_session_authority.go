package state

import (
	"context"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

// one deadline retains the earliest original fact, including eligibility before
// a shared direct-provider refresh writes its extension. publication cannot turn
// that refresh into reactivation or slide a login intent/authentication budget.
type oidcSessionAuthority struct {
	expiresAt time.Time
	company   bool
}

func (a *oidcSessionAuthority) bound(until time.Time) {
	if !until.IsZero() && until.Before(a.expiresAt) {
		a.expiresAt = until
	}
}

func observeOIDCSessionAuthority(ctx context.Context, q *controlstatedb.Queries, verified OIDCIdentity, identity string, companyExpiry *time.Time, refreshUntil time.Time) (oidcSessionAuthority, error) {
	authority := oidcSessionAuthority{expiresAt: verified.AssertionExpiry, company: verified.CompanyIntent != nil}
	authority.bound(refreshUntil)
	if !authority.company {
		return authority, nil
	}
	if len(verified.TeamContexts) != 1 || companyExpiry == nil || companyExpiry.IsZero() {
		return authority, ErrControlAuthentication
	}
	authority.bound(*companyExpiry)
	intent, err := q.LockCompanyLoginIntent(ctx, verified.CompanyIntent.ID)
	if err != nil {
		return authority, publisherLookupError(err, ErrControlAuthentication)
	}
	if !intent.ExpiresAt.Valid {
		return authority, ErrControlAuthentication
	}
	authority.bound(intent.ExpiresAt.Time)
	proof := verified.TeamContexts[0]
	eligibility, err := q.GetCompanyEligibility(ctx, controlstatedb.GetCompanyEligibilityParams{IdentityConnectionID: proof.IdentityConnectionID, IdentityID: identity})
	if err != nil {
		return authority, publisherLookupError(err, ErrControlAuthentication)
	}
	if !eligibility.ValidUntil.Valid || !eligibility.Eligible || eligibility.Subject != proof.Subject || eligibility.ConnectionRevision != proof.ConnectionRevision {
		return authority, ErrControlAuthentication
	}
	authority.bound(eligibility.ValidUntil.Time)
	return authority, nil
}

func (a oidcSessionAuthority) publish(ctx context.Context, q *controlstatedb.Queries, identity, session string, clock authorizationClock) error {
	if err := q.FlushChangePublications(ctx); err != nil {
		return err
	}
	if !a.expiresAt.After(clock.current()) {
		return ErrControlAuthentication
	}
	if a.company {
		valid, err := q.CompanySessionRefreshValid(ctx, controlstatedb.CompanySessionRefreshValidParams{IdentityID: identity, SessionID: session, Now: timestamptz(clock.current())})
		if err != nil {
			return err
		}
		if !valid.Valid || !valid.Bool {
			return ErrControlAuthentication
		}
	}
	// proof validation can also wait. retain the same captured deadline after it.
	if !a.expiresAt.After(clock.current()) {
		return ErrControlAuthentication
	}
	return nil
}
