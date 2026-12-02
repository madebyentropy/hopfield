package state

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/oidc"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

func TestIntegrationDNSAuthorityPollDoesNotWriteDomainPolicy(t *testing.T) {
	d, now, owner, team := newAuthorityTeam(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	service, err := d.CreateServiceAt(ctx, team.ID, owner, "poll-policy", "poll-policy", ServicePlacement{}, now, ServiceMetadata{Protocol: "tcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	domain, err := d.ClaimTeamDomain(ctx, ClaimDomainRequest{IdentityID: owner, TeamID: team.ID, Domain: "poll-scope.example.test", IdempotencyKey: "poll-scope", RequestDigest: sha256.Sum256([]byte("poll-scope"))}, now)
	if err != nil {
		t.Fatal(err)
	}
	work, found, err := d.ClaimDNSAuthorityWork(ctx, "poll-scope", now, time.Minute)
	if err != nil || !found || work.Reference != domain.DNSAuthorityReference {
		t.Fatal("claim", found, err)
	}
	var beforeDomain string
	var beforePolicy int64
	if err := d.pool.QueryRow(ctx, `SELECT xmin::text FROM control.domains WHERE id=$1`, domain.ID).Scan(&beforeDomain); err != nil {
		t.Fatal(err)
	}
	if err := d.pool.QueryRow(ctx, `SELECT revision FROM control.visitor_policies WHERE resource_id=$1`, service.ID).Scan(&beforePolicy); err != nil {
		t.Fatal(err)
	}
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if _, err := controlstatedb.New(gate).LockLocalTeamForSession(ctx, team.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := gate.Exec(ctx, `SELECT resource_id FROM control.visitor_policies WHERE resource_id=$1 FOR UPDATE`, service.ID); err != nil {
		t.Fatal(err)
	}
	// a poll needs neither an exclusive team guard nor a service policy write.
	if _, err := d.SaveDNSAuthorityWork(ctx, work, now); err != nil {
		t.Fatal("ordinary delegation poll blocked on unrelated authority", err)
	}
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var afterDomain string
	var afterPolicy int64
	if err := d.pool.QueryRow(ctx, `SELECT xmin::text FROM control.domains WHERE id=$1`, domain.ID).Scan(&afterDomain); err != nil {
		t.Fatal(err)
	}
	if err := d.pool.QueryRow(ctx, `SELECT revision FROM control.visitor_policies WHERE resource_id=$1`, service.ID).Scan(&afterPolicy); err != nil {
		t.Fatal(err)
	}
	if afterDomain != beforeDomain || afterPolicy != beforePolicy {
		t.Fatal("ordinary poll rewrote domain or visitor authority", beforeDomain, afterDomain, beforePolicy, afterPolicy)
	}
	if _, err := d.SaveDNSAuthorityWork(ctx, work, now); !errors.Is(err, ErrDNSAuthorityWorkStale) {
		t.Fatal("acknowledged poll replay was accepted", err)
	}
}

func TestIntegrationDirectOIDCRoutineLoginDoesNotWriteServicePolicy(t *testing.T) {
	d, now, owner, team := newAuthorityTeam(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	service, err := d.CreateServiceAt(ctx, team.ID, owner, "direct-refresh", "direct-refresh", ServicePlacement{}, now, ServiceMetadata{Protocol: "tcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	const issuer, subject = "https://direct.example.test", "routine-direct-subject"
	if err := d.ConfigureOIDCAdmissions(ctx, issuer, []oidc.AdmissionRule{{Team: team.DisplayName, SourceID: "direct", Subjects: []string{subject}}}, now); err != nil {
		t.Fatal(err)
	}
	login := func(assertion string) ControlSession {
		t.Helper()
		intent, err := d.CreateCompanyLoginIntent(ctx, team.ID, issuer, "direct-client", "https://control.example.test/callback", now)
		if err != nil {
			t.Fatal(err)
		}
		identity := OIDCIdentity{
			Issuer: issuer, Subject: subject, DisplayName: "Direct member",
			AssertionDigest: sha256.Sum256([]byte(assertion)), AssertionExpiry: now.Add(time.Minute),
			AuthenticatedAt: now, Nonce: intent.Nonce, ClientID: intent.ClientID,
			CompanyIntent: &CompanyIntentBinding{ID: intent.ID, BindingToken: intent.BindingToken, RedirectURI: intent.RedirectURI},
		}
		session, err := d.CreateOIDCControlSession(ctx, "tunnels.example.test", identity, time.Hour, 24*time.Hour, now)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	first := login("direct-first")
	connection := d.oidcAdmissions[team.ID].connection
	before, err := controlstatedb.New(d.pool).GetCompanyEligibility(ctx, controlstatedb.GetCompanyEligibilityParams{IdentityConnectionID: connection, IdentityID: first.Identity.Identity.ID})
	if err != nil {
		t.Fatal(err)
	}
	var beforePolicy int64
	if err := d.pool.QueryRow(ctx, `SELECT revision FROM control.visitor_policies WHERE resource_id=$1`, service.ID).Scan(&beforePolicy); err != nil {
		t.Fatal(err)
	}
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if _, err := controlstatedb.New(gate).LockLocalTeamForSession(ctx, team.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := gate.Exec(ctx, `SELECT resource_id FROM control.visitor_policies WHERE resource_id=$1 FOR UPDATE`, service.ID); err != nil {
		t.Fatal(err)
	}
	second := login("direct-second")
	if second.Identity.Identity.ID != first.Identity.Identity.ID {
		t.Fatal("routine direct login replaced its identity")
	}
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := controlstatedb.New(d.pool).GetCompanyEligibility(ctx, controlstatedb.GetCompanyEligibilityParams{IdentityConnectionID: connection, IdentityID: first.Identity.Identity.ID})
	if err != nil || after.Revision != before.Revision+1 || after.ValidUntil.Time.Before(before.ValidUntil.Time) {
		t.Fatal("direct login lost monotonic eligibility", before, after, err)
	}
	var afterPolicy int64
	if err := d.pool.QueryRow(ctx, `SELECT revision FROM control.visitor_policies WHERE resource_id=$1`, service.ID).Scan(&afterPolicy); err != nil || afterPolicy != beforePolicy {
		t.Fatal("routine direct login rewrote live service policy", beforePolicy, afterPolicy, err)
	}
}

func TestIntegrationCompanyRoutineRefreshDoesNotWriteServicePolicy(t *testing.T) {
	d, now, owner, team := newAuthorityTeam(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p := companyTestPrincipal(t, d, newOIDCSession(t, d, now), now)
	service, err := d.CreateServiceAt(ctx, team.ID, owner, "company-refresh", "company-refresh", ServicePlacement{}, now, ServiceMetadata{Protocol: "tcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := companyTestConnection(t, d, team.ID, p, "approval", now)
	var ownerMember string
	if err := d.pool.QueryRow(ctx, `SELECT id FROM control.team_memberships WHERE team_id=$1 AND identity_id=$2`, team.ID, owner).Scan(&ownerMember); err != nil {
		t.Fatal(err)
	}
	if err := d.RecoverCompanyOwner(ctx, p, team.ID, ownerMember, now); err != nil {
		t.Fatal(err)
	}
	setup, err := d.BeginIdentityConnectionSetup(ctx, p, CreateIdentityConnectionRequest{TeamID: team.ID, Issuer: c.Issuer, SourceID: "pending-refresh", Admission: "approval", ReplaceID: c.ID, ExpectedRevision: c.Revision}, now)
	if err != nil {
		t.Fatal(err)
	}
	invitation, err := d.CreateTeamInvitation(ctx, authorityInvitationRequest(owner, team.ID, "routine-exception", now), now)
	if err != nil {
		t.Fatal(err)
	}
	const request = "caq_routine_refresh"
	if _, err := d.pool.Exec(ctx, `INSERT INTO control.company_admission_requests(id,team_id,identity_connection_id,connection_revision,identity_id,subject,member_slug,state,created_at) VALUES($1,$2,$3,$4,$5,$6,'owner','pending',$7)`, request, team.ID, c.ID, c.Revision, owner, "directory/"+owner, now); err != nil {
		t.Fatal(err)
	}
	var beforePolicy, beforeTeam int64
	if err := d.pool.QueryRow(ctx, `SELECT revision FROM control.visitor_policies WHERE resource_id=$1`, service.ID).Scan(&beforePolicy); err != nil {
		t.Fatal(err)
	}
	if err := d.pool.QueryRow(ctx, `SELECT policy_revision FROM control.teams WHERE id=$1`, team.ID).Scan(&beforeTeam); err != nil {
		t.Fatal(err)
	}
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if _, err := controlstatedb.New(gate).LockLocalTeamForSession(ctx, team.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := gate.Exec(ctx, `SELECT resource_id FROM control.visitor_policies WHERE resource_id=$1 FOR UPDATE`, service.ID); err != nil {
		t.Fatal(err)
	}
	r := ProvisionCompanyEligibilityRequest{TeamID: team.ID, IdentityConnectionID: c.ID, ConnectionRevision: c.Revision, IdentityID: owner, Subject: "directory/" + owner, Revision: 2, Eligible: true, ValidUntil: now.Add(5 * time.Hour)}
	if err := d.ProvisionCompanyEligibility(ctx, c.ProvisioningToken, r, now); err != nil {
		t.Fatal("unchanged eligibility refresh blocked on team/policy", err)
	}
	if err := d.ProvisionCompanyEligibility(ctx, c.ProvisioningToken, r, now); err != nil {
		t.Fatal("refresh replay", err)
	}
	r.IdentityConnectionID, r.ConnectionRevision, r.Revision = setup.ID, setup.Revision, 1
	if err := d.ProvisionCompanyEligibility(ctx, setup.SetupToken, r, now); err != nil {
		t.Fatal("pending-source provisioning blocked on live policy", err)
	}
	rotated, err := d.RotateCompanyProvisioningToken(ctx, p, team.ID, c.ID, c.Revision, now)
	if err != nil {
		t.Fatal("provisioning-token rotation blocked on live policy", err)
	}
	// this is the previous writer's INSERT shape too: issuing a new proof must
	// not rewrite policies for sessions that already exist.
	if _, err := d.pool.Exec(ctx, `INSERT INTO control.company_session_contexts(session_id,team_id,identity_connection_id,connection_revision,subject,authenticated_at,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, p.SessionID, team.ID, c.ID, c.Revision, "directory/"+owner, now, now.Add(time.Hour)); err != nil {
		t.Fatal("new company session proof blocked on live policy", err)
	}
	for range 2 {
		if err := d.DecideCompanyAdmission(ctx, p, team.ID, request, c.Revision, "denied", now); err != nil {
			t.Fatal("pending denial/replay blocked on live policy", err)
		}
	}
	if result, err := d.RequestCompanyAdmission(ctx, p, team.ID, c.ID, c.Revision, "owner", now); err != nil || result.State != "denied" {
		t.Fatal("approval-mode request replay changed authority/history", result, err)
	}
	if err := d.SetCompanyInvitationException(ctx, p, team.ID, invitation.Invitation.ID, true, now); err != nil {
		t.Fatal("pending invitation decision blocked on live policy", err)
	}
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var afterPolicy, afterTeam int64
	if err := d.pool.QueryRow(ctx, `SELECT revision FROM control.visitor_policies WHERE resource_id=$1`, service.ID).Scan(&afterPolicy); err != nil || afterPolicy != beforePolicy {
		t.Fatal("routine company work changed live policy", beforePolicy, afterPolicy, err)
	}
	if err := d.pool.QueryRow(ctx, `SELECT policy_revision FROM control.teams WHERE id=$1`, team.ID).Scan(&afterTeam); err != nil || afterTeam != beforeTeam {
		t.Fatal("routine company work advanced authority revision", beforeTeam, afterTeam, err)
	}
	if err := d.DecideCompanyAdmission(ctx, p, team.ID, request, c.Revision, "approved", now); err != nil {
		t.Fatal("existing membership approval", err)
	}
	if err := d.pool.QueryRow(ctx, `SELECT policy_revision FROM control.teams WHERE id=$1`, team.ID).Scan(&afterTeam); err != nil || afterTeam != beforeTeam {
		t.Fatal("repeated/existing approval fabricated an authority change", beforeTeam, afterTeam, err)
	}
	r.IdentityConnectionID, r.ConnectionRevision, r.Revision = c.ID, c.Revision, 3
	if err := d.ProvisionCompanyEligibility(ctx, c.ProvisioningToken, r, now); !errors.Is(err, ErrAuthorityAccess) {
		t.Fatal("rotation left the previous provisioning token usable", err)
	}
	if err := d.ProvisionCompanyEligibility(ctx, rotated.ProvisioningToken, r, now); err != nil {
		t.Fatal("rotated provisioning token is unusable", err)
	}
	r.Revision, r.Eligible = 4, false
	if err := d.ProvisionCompanyEligibility(ctx, rotated.ProvisioningToken, r, now); err != nil {
		t.Fatal("actual eligibility reduction", err)
	}
	if err := d.pool.QueryRow(ctx, `SELECT revision FROM control.visitor_policies WHERE resource_id=$1`, service.ID).Scan(&afterPolicy); err != nil || afterPolicy <= beforePolicy {
		t.Fatal("eligibility reduction failed to invalidate live policy", beforePolicy, afterPolicy, err)
	}
}
