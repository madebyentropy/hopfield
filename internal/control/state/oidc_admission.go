package state

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/madebyentropy/tnl/internal/control/oidc"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/naming"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
)

type configuredAdmission struct {
	issuer, connection string
	rule               oidc.AdmissionRule
}

// ConfigureOIDCAdmissions runs once before serving. an existing/retired source
// is never replaced by configuration reconciliation; replacement is an explicit
// owner operation, and the new source's eligibility stays independently scoped.
func (d *Database) ConfigureOIDCAdmissions(ctx context.Context, issuer string, rules []oidc.AdmissionRule, now time.Time) (retErr error) {
	if len(rules) == 0 {
		return nil
	}
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(ctx, tx, "configure OIDC admissions", &retErr)()
	q := controlstatedb.New(tx)
	configured := map[string]configuredAdmission{}
	type resolvedAdmission struct {
		team controlstatedb.ControlTeam
		rule oidc.AdmissionRule
	}
	resolved := make([]resolvedAdmission, 0, len(rules))
	for _, rule := range rules {
		if !naming.ValidAuthorityLabel(rule.Team) {
			return ErrAuthorityInvalid
		}
		team, err := q.FindSeedTeam(ctx, rule.Team)
		if err != nil {
			return err
		}
		resolved = append(resolved, resolvedAdmission{team: team, rule: rule})
	}
	// transfers and other multi-team writers order by immutable team ID, not
	// the public name. acquire every guard before changing a source.
	slices.SortFunc(resolved, func(a, b resolvedAdmission) int { return strings.Compare(a.team.ID, b.team.ID) })
	for _, admission := range resolved {
		if _, err := q.LockLocalTeamForMutation(ctx, admission.team.ID); err != nil {
			return err
		}
	}
	for _, admission := range resolved {
		team, rule := admission.team, admission.rule
		current, err := q.FindSeedTeam(ctx, rule.Team)
		if err != nil {
			return err
		}
		if current.ID != team.ID {
			return ErrAuthorityConflict
		}
		key, _ := json.Marshal([]string{"oidc-admission", issuer, team.ID, rule.SourceID})
		inserted, err := q.ConsumeAuthenticationSeed(ctx, controlstatedb.ConsumeAuthenticationSeedParams{SeedKey: string(key), AppliedAt: timestamptz(now)})
		if err != nil {
			return err
		}
		var id string
		err = tx.QueryRow(ctx, `SELECT id FROM control.identity_connections WHERE team_id=$1 AND issuer=$2 AND source_id=$3 ORDER BY created_at DESC LIMIT 1`, team.ID, issuer, rule.SourceID).Scan(&id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if id == "" && inserted == 1 {
			id, err = opaqueid.New("icn_")
			if err != nil {
				return err
			}
			secret, err := companyRandom()
			if err != nil {
				return err
			}
			digest := sha256.Sum256([]byte(secret))
			_, err = tx.Exec(ctx, `INSERT INTO control.identity_connections(id,team_id,issuer,source_id,admission,state,revision,provisioning_digest,setup_digest,setup_expires_at,activated_at,created_by_identity_id,created_at,updated_at) VALUES($1,$2,$3,$4,'managed','active',1,$5,$5,$6,$6,$7,$6,$6)`, id, team.ID, issuer, rule.SourceID, digest[:], now, team.CreatedByIdentityID)
			if err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `UPDATE control.teams SET company_sign_in_required=true,policy_revision=policy_revision+1 WHERE id=$1`, team.ID); err != nil {
				return err
			}
		}
		if id != "" {
			configured[team.ID] = configuredAdmission{issuer: issuer, connection: id, rule: rule}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	d.oidcAdmissions = configured
	return nil
}

// mapDirectOIDCAdmission runs inside the session transaction. only server-owned
// rules and signed standard claims can produce a direct-provider team context.
func (d *Database) mapDirectOIDCAdmission(ctx context.Context, q *controlstatedb.Queries, identityID string, i *OIDCIdentity, clock authorizationClock) (refreshUntil time.Time, err error) {
	now := clock.current()
	if i.CompanyIntent == nil {
		return refreshUntil, nil
	}
	intent, err := q.LockCompanyLoginIntent(ctx, i.CompanyIntent.ID)
	if err != nil {
		return refreshUntil, err
	}
	if !intent.ExpiresAt.Time.After(clock.current()) {
		return refreshUntil, ErrControlAuthentication
	}
	a, configured := d.oidcAdmissions[intent.TeamID]
	if !configured {
		return refreshUntil, nil
	}
	if a.issuer != i.Issuer || a.connection != intent.IdentityConnectionID || len(i.TeamContexts) != 0 || !a.rule.Allows(oidc.Identity{Subject: i.Subject, TenantID: i.TenantID, HostedDomain: i.HostedDomain, Groups: i.Groups}) {
		return refreshUntil, ErrControlAuthentication
	}
	if i.AuthenticatedAt.IsZero() || i.AuthenticatedAt.Unix() <= 0 || i.AuthenticatedAt.After(now.Add(time.Minute)) || !i.AuthenticatedAt.Add(CompanyAuthenticationLifetime).After(now) {
		return refreshUntil, ErrControlAuthentication
	}
	previous, err := q.GetCompanyEligibility(ctx, controlstatedb.GetCompanyEligibilityParams{IdentityConnectionID: a.connection, IdentityID: identityID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return refreshUntil, err
	}
	history, err := q.HasTeamMembershipHistory(ctx, controlstatedb.HasTeamMembershipHistoryParams{TeamID: intent.TeamID, IdentityID: identityID})
	if err != nil {
		return refreshUntil, err
	}
	key, _ := json.Marshal([]string{"oidc-member-binding", intent.TeamID, identityID})
	bound, err := q.AuthenticationSeedApplied(ctx, string(key))
	if err != nil {
		return refreshUntil, err
	}
	// first admission and reactivation change authority. existing current
	// subjects only extend eligibility under a shared team guard.
	routine := bound && history && previous.IdentityID != "" && previous.Subject == i.Subject && previous.Eligible &&
		previous.ConnectionRevision == intent.ConnectionRevision && previous.ValidUntil.Time.After(clock.current())
	guard := q.LockLocalTeamForMutation
	if routine {
		guard = q.LockLocalTeamForSession
	}
	if _, err := guard(ctx, intent.TeamID); err != nil {
		return refreshUntil, publisherLookupError(err, ErrControlAuthentication)
	}
	if err := q.LockCompanyEligibilitySubject(ctx, controlstatedb.LockCompanyEligibilitySubjectParams{ConnectionID: a.connection, IdentityID: identityID}); err != nil {
		return refreshUntil, err
	}
	c, err := q.GetCurrentIdentityConnection(ctx, intent.TeamID)
	if err != nil {
		return refreshUntil, err
	}
	if c.ID != a.connection || c.Revision != intent.ConnectionRevision || identityConnectionState(c.State) != identityConnectionActive {
		return refreshUntil, ErrControlAuthentication
	}
	// only first-ever membership admission is automatic. tombstones, suspension,
	// roles, and bindings to another source are never overwritten.
	history, err = q.HasTeamMembershipHistory(ctx, controlstatedb.HasTeamMembershipHistoryParams{TeamID: intent.TeamID, IdentityID: identityID})
	if err != nil {
		return refreshUntil, err
	}
	previous, err = q.GetCompanyEligibility(ctx, controlstatedb.GetCompanyEligibilityParams{IdentityConnectionID: c.ID, IdentityID: identityID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return refreshUntil, err
	}
	if err == nil && previous.Subject != i.Subject {
		return refreshUntil, ErrControlAuthentication
	}
	if routine && (!history || previous.IdentityID == "" || !previous.Eligible || previous.ConnectionRevision != c.Revision || !previous.ValidUntil.Time.After(clock.current())) {
		// the caller rolls back the assertion/session transaction. a retry
		// must choose its guard again rather than upgrading after children.
		return refreshUntil, ErrControlAuthentication
	}
	if routine {
		refreshUntil = previous.ValidUntil.Time
	}
	if !history {
		membership, err := opaqueid.New(opaqueid.MembershipPrefix)
		if err != nil {
			return refreshUntil, err
		}
		reservation, err := opaqueid.New(opaqueid.SlugReservationPrefix)
		if err != nil {
			return refreshUntil, err
		}
		slug, err := generatedMemberSlug()
		if err != nil {
			return refreshUntil, err
		}
		label, err := d.membershipManagedLabel(ctx, q, intent.TeamID, slug, now)
		if err != nil {
			return refreshUntil, err
		}
		if err := q.CreateActiveSlugReservation(ctx, controlstatedb.CreateActiveSlugReservationParams{ID: reservation, TeamID: intent.TeamID, MemberSlug: slug, IdentityID: text(identityID), CreatedAt: timestamptz(now)}); err != nil {
			return refreshUntil, err
		}
		if err := q.CreateSeedMember(ctx, controlstatedb.CreateSeedMemberParams{ID: membership, TeamID: intent.TeamID, IdentityID: identityID, SlugReservationID: reservation, ManagedLabel: label, CreatedAt: timestamptz(now)}); err != nil {
			return refreshUntil, err
		}
	}
	first, err := q.ConsumeAuthenticationSeed(ctx, controlstatedb.ConsumeAuthenticationSeedParams{SeedKey: string(key), AppliedAt: timestamptz(now)})
	if err != nil {
		return refreshUntil, err
	}
	if first == 1 {
		if routine {
			return refreshUntil, ErrControlAuthentication
		}
		if err := q.BindInitialOIDCMembership(ctx, controlstatedb.BindInitialOIDCMembershipParams{TeamID: intent.TeamID, IdentityID: identityID, ConnectionID: text(c.ID)}); err != nil {
			return refreshUntil, err
		}
	}
	digest := sha256.Sum256([]byte(i.Issuer + "\x00" + i.Subject))
	until := i.AuthenticatedAt.Add(CompanyAuthenticationLifetime)
	if previous.ConnectionRevision == c.Revision && previous.Eligible && previous.ValidUntil.Time.After(until) {
		until = previous.ValidUntil.Time
	}
	if err := q.PutCompanyEligibility(ctx, controlstatedb.PutCompanyEligibilityParams{IdentityConnectionID: c.ID, TeamID: intent.TeamID, IdentityID: identityID, Subject: i.Subject, ConnectionRevision: c.Revision, Revision: previous.Revision + 1, Eligible: true, ValidUntil: timestamptz(until), RequestDigest: digest[:], Now: timestamptz(now)}); err != nil {
		return refreshUntil, err
	}
	i.TeamContexts = []oidc.TeamContext{{TeamID: intent.TeamID, IdentityConnectionID: c.ID, ConnectionRevision: c.Revision, SourceID: c.SourceID, Subject: i.Subject, AuthenticatedAt: i.AuthenticatedAt.Unix()}}
	return refreshUntil, nil
}
