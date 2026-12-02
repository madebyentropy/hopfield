package authority

import (
	"crypto/hmac"
	"crypto/sha256"
	"net/http"
	"strings"
	"time"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	authorityv1 "github.com/madebyentropy/tnl/pkg/api/control/authority/v1"
)

func (h *handler) teamHuman(w http.ResponseWriter, r *http.Request, body any) (string, bool) {
	i, nonce, ok := h.verifiedHumanRequest(w, r, body, controlstate.TeamActorNonce, true)
	if !ok {
		return "", false
	}
	if h.store == nil {
		writeProblem(w, 503, authorityv1.Unavailable, "team management is unavailable")
		return "", false
	}
	actor, err := h.store.ResolveCompanyAccount(r.Context(), i.Issuer, i.Subject)
	if err != nil {
		serviceAccessError(r.Context(), w, "resolve team actor", err)
		return "", false
	}
	*r = *r.WithContext(controlstate.WithTeamActorProof(r.Context(), companyOIDCIdentity(i), nonce))
	return actor, true
}

func (h *handler) CreateWebsiteTeam(w http.ResponseWriter, r *http.Request, p authorityv1.CreateWebsiteTeamParams) {
	var body authorityv1.CreateTeamRequest
	actor, ok := h.teamHuman(w, r, &body)
	if !ok {
		return
	}
	digest, err := authorityRequestDigest(body)
	if err != nil {
		writeProblem(w, 400, authorityv1.InvalidRequest, "invalid team")
		return
	}
	team, err := h.store.CreateTeam(r.Context(), controlstate.CreateTeamRequest{
		IdentityID: actor, IdempotencyKey: p.IdempotencyKey, RequestDigest: digest,
		DisplayName: string(body.DisplayName), MemberSlug: optionalMemberSlug(body.MemberSlug),
	}, time.Now())
	if err != nil {
		serviceAccessError(r.Context(), w, "create website team", err)
		return
	}
	writeJSON(w, 201, teamResponse(team))
}

func (h *handler) ListWebsiteTeamMemberships(w http.ResponseWriter, r *http.Request, team authorityv1.TeamID, _ authorityv1.ListWebsiteTeamMembershipsParams) {
	actor, ok := h.teamHuman(w, r, nil)
	if !ok {
		return
	}
	rows, err := h.store.ListTeamMemberships(r.Context(), actor, team)
	if err != nil {
		serviceAccessError(r.Context(), w, "list website memberships", err)
		return
	}
	page := authorityv1.MembershipPage{Memberships: make([]authorityv1.Membership, len(rows))}
	for i, row := range rows {
		page.Memberships[i] = membershipResponse(row)
	}
	writeJSON(w, 200, page)
}

func (h *handler) SetWebsiteMembershipRole(w http.ResponseWriter, r *http.Request, team authorityv1.TeamID, member authorityv1.MembershipID, _ authorityv1.SetWebsiteMembershipRoleParams) {
	var body authorityv1.SetMembershipRoleRequest
	actor, ok := h.teamHuman(w, r, &body)
	if !ok {
		return
	}
	row, err := h.store.SetMembershipRole(r.Context(), actor, team, member, controlstate.TeamRole(body.Role), time.Now())
	if err != nil {
		serviceAccessError(r.Context(), w, "set website membership role", err)
		return
	}
	writeJSON(w, 200, membershipResponse(row))
}

func (h *handler) RemoveWebsiteMembership(w http.ResponseWriter, r *http.Request, team authorityv1.TeamID, member authorityv1.MembershipID, _ authorityv1.RemoveWebsiteMembershipParams) {
	actor, ok := h.teamHuman(w, r, nil)
	if !ok {
		return
	}
	if err := h.store.RemoveMembership(r.Context(), actor, team, member, time.Now()); err != nil {
		serviceAccessError(r.Context(), w, "remove website membership", err)
		return
	}
	w.WriteHeader(204)
}

func (h *handler) ListWebsiteTeamInvitations(w http.ResponseWriter, r *http.Request, team authorityv1.TeamID, _ authorityv1.ListWebsiteTeamInvitationsParams) {
	actor, ok := h.teamHuman(w, r, nil)
	if !ok {
		return
	}
	rows, err := h.store.ListTeamInvitations(r.Context(), actor, team, time.Now())
	if err != nil {
		serviceAccessError(r.Context(), w, "list website invitations", err)
		return
	}
	page := authorityv1.InvitationPage{Invitations: make([]authorityv1.Invitation, len(rows))}
	for i, row := range rows {
		page.Invitations[i] = invitationResponse(row)
	}
	writeJSON(w, 200, page)
}

func (h *handler) CreateWebsiteTeamInvitation(w http.ResponseWriter, r *http.Request, team authorityv1.TeamID, p authorityv1.CreateWebsiteTeamInvitationParams) {
	var body authorityv1.CreateWebsiteInvitationRequest
	actor, ok := h.teamHuman(w, r, &body)
	if !ok {
		return
	}
	email := ""
	if body.EmailRestriction != nil {
		email = strings.ToLower(strings.TrimSpace(string(*body.EmailRestriction)))
	}
	body.EmailRestriction = nil
	// the canonical body, actor, team and retry key bind the derived delivery
	// secret. website credential rotation intentionally ends old secret retries.
	digest, err := authorityRequestDigest(struct {
		Body  authorityv1.CreateWebsiteInvitationRequest `json:"body"`
		Email string                                     `json:"email"`
	}{body, email})
	if err != nil {
		writeProblem(w, 400, authorityv1.InvalidRequest, "invalid invitation")
		return
	}
	mac := hmac.New(sha256.New, []byte(h.config.WebServiceSecret))
	mac.Write([]byte("tnl.website.team.invitation.v1\n" + actor))
	row, err := h.store.CreateTeamInvitation(r.Context(), controlstate.CreateInvitationRequest{
		IdentityID: actor, TeamID: team, IdempotencyKey: p.IdempotencyKey, RequestDigest: digest,
		MemberSlug: optionalMemberSlug(body.MemberSlug), AssignMemberSlug: true, InitialRole: controlstate.TeamRole(body.InitialRole),
		ExpiresAt: body.ExpiresAt, EmailRestriction: email, RetrySecret: mac.Sum(nil), SendEmail: h.config.EmailDelivery,
		PersonalAccountException: body.PersonalAccountException != nil && *body.PersonalAccountException,
	}, time.Now())
	if err != nil {
		serviceAccessError(r.Context(), w, "create website invitation", err)
		return
	}
	writeJSON(w, 201, authorityv1.WebsiteInvitationSecret{Invitation: invitationResponse(row.Invitation), Secret: row.Secret, EmailDelivery: authorityv1.WebsiteInvitationSecretEmailDelivery(row.EmailDelivery)})
}

func (h *handler) RevokeWebsiteTeamInvitation(w http.ResponseWriter, r *http.Request, team authorityv1.TeamID, invitation authorityv1.InvitationID, _ authorityv1.RevokeWebsiteTeamInvitationParams) {
	actor, ok := h.teamHuman(w, r, nil)
	if !ok {
		return
	}
	if err := h.store.RevokeTeamInvitation(r.Context(), actor, team, invitation, time.Now()); err != nil {
		serviceAccessError(r.Context(), w, "revoke website invitation", err)
		return
	}
	w.WriteHeader(204)
}
