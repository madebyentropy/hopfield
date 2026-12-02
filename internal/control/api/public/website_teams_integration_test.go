package public

import (
	"net/http/httptest"
	"testing"
	"time"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/security/credentials"
	authorityv1 "github.com/madebyentropy/tnl/pkg/api/control/authority/v1"
)

func (f *companyHTTPFixture) teamCall(method, path, sub string, body any, key string) *httptest.ResponseRecorder {
	f.t.Helper()
	var raw []byte
	if body != nil {
		raw = f.encode(body)
	}
	token := f.serviceToken(sub, method, path, raw, map[string]any{"nonce": controlstate.TeamActorNonce(method, path, raw)})
	return f.serviceRawKey(method, path, companyWebsiteSecret, token, raw, key)
}

func TestIntegrationWebsiteTeamAssertionExpiresAfterMembershipWait(t *testing.T) {
	f, owner, recipient, team := serviceActorTeamFixture(t)
	var invitation authorityv1.InvitationSecret
	base := "/v1/service/teams/" + team.ID
	serviceResult(t, f.teamCall("POST", base+"/invitations", serviceOwnerSub, map[string]any{
		"member_slug": "waiting-member", "initial_role": "member", "expires_at": f.now.Add(time.Hour),
		"personal_account_exception": false,
	}, "waiting-invitation"), 201, &invitation)
	member, err := f.d.AcceptInvitation(t.Context(), recipient.Identity.Identity.Id, credentials.InvitationToken(invitation.Secret), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.sql.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), `SELECT id FROM control.team_memberships WHERE id=$1 FOR UPDATE`, member.ID); err != nil {
		t.Fatal(err)
	}
	target := base + "/memberships/" + member.ID
	raw := f.encode(map[string]any{"role": "admin"})
	expires := time.Now().Add(2 * time.Second).Truncate(time.Second)
	token := f.serviceToken(serviceOwnerSub, "PATCH", target, raw, map[string]any{
		"nonce": controlstate.TeamActorNonce("PATCH", target, raw), "exp": expires.Unix(),
	})
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.serviceRaw("PATCH", target, companyWebsiteSecret, token, raw) }()
	select {
	case <-done:
		t.Fatal("role change did not wait for its target membership")
	case <-time.After(150 * time.Millisecond):
	}
	<-time.After(time.Until(expires.Add(100 * time.Millisecond)))
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case response := <-done:
		serviceProblem(t, response, 401, authorityv1.Unauthenticated)
	case <-time.After(5 * time.Second):
		t.Fatal("role change did not finish after releasing the membership")
	}
	members, err := f.d.ListTeamMemberships(t.Context(), owner.Identity.Identity.Id, team.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, current := range members {
		if current.ID == member.ID && current.Role != controlstate.TeamRoleMember {
			t.Fatal("expired assertion committed a role change")
		}
	}
}

func TestIntegrationWebsiteTeamManagement(t *testing.T) {
	f, owner, recipient, team := serviceActorTeamFixture(t)
	base := "/v1/service/teams/" + team.ID
	list := base + "/memberships"
	var members authorityv1.MembershipPage
	serviceResult(t, f.teamCall("GET", list, serviceOwnerSub, nil, ""), 200, &members)
	if len(members.Memberships) != 1 || members.Memberships[0].IdentityId != owner.Identity.Identity.Id {
		t.Fatal("wrong team membership inventory")
	}
	// a service-access assertion cannot become team management authority.
	serviceProblem(t, f.serviceCall("GET", list, serviceOwnerSub, nil, nil), 401, authorityv1.Unauthenticated)
	token := f.serviceToken(serviceOwnerSub, "GET", list, nil, map[string]any{"nonce": controlstate.TeamActorNonce("GET", list, nil)})
	serviceResult(t, f.serviceRaw("GET", list, companyWebsiteSecret, token, nil), 200, nil)
	serviceProblem(t, f.serviceRaw("GET", list, companyWebsiteSecret, token, nil), 401, authorityv1.Unauthenticated)
	serviceProblem(t, f.teamCall("GET", list, serviceRecipientSub, nil, ""), 404, authorityv1.NotFound)
	for _, path := range []string{list + "?cursor=other", base + "/invitations"} {
		proof := f.serviceToken(serviceOwnerSub, "GET", list, nil, map[string]any{"nonce": controlstate.TeamActorNonce("GET", list, nil)})
		serviceProblem(t, f.serviceRaw("GET", path, companyWebsiteSecret, proof, nil), 401, authorityv1.Unauthenticated)
	}
	ownerID := members.Memberships[0].Id
	serviceProblem(t, f.teamCall("PATCH", list+"/"+ownerID, serviceOwnerSub, map[string]any{"role": "member"}, ""), 409, authorityv1.Conflict)
	serviceProblem(t, f.teamCall("DELETE", list+"/"+ownerID, serviceOwnerSub, nil, ""), 409, authorityv1.Conflict)
	roleBody := f.encode(map[string]any{"role": "member"})
	rolePath := list + "/" + ownerID
	proof := f.serviceToken(serviceOwnerSub, "PATCH", rolePath, roleBody, map[string]any{"nonce": controlstate.TeamActorNonce("PATCH", rolePath, roleBody)})
	serviceProblem(t, f.serviceRaw("PATCH", rolePath, companyWebsiteSecret, proof, append(roleBody, ' ')), 401, authorityv1.Unauthenticated)
	serviceProblem(t, f.serviceRaw("DELETE", rolePath, companyWebsiteSecret, proof, nil), 401, authorityv1.Unauthenticated)
	body := map[string]any{"member_slug": "visitor", "initial_role": "member", "expires_at": f.now.Add(time.Hour), "personal_account_exception": false}
	var invitation, retry authorityv1.InvitationSecret
	serviceResult(t, f.teamCall("POST", base+"/invitations", serviceOwnerSub, body, "invite-person"), 201, &invitation)
	serviceResult(t, f.teamCall("POST", base+"/invitations", serviceOwnerSub, body, "invite-person"), 201, &retry)
	if invitation.Secret == "" || retry.Secret != invitation.Secret || retry.Invitation.Id != invitation.Invitation.Id {
		t.Fatal("lost-response retry changed the invitation or delivery secret")
	}
	var invitations authorityv1.InvitationPage
	serviceResult(t, f.teamCall("GET", base+"/invitations", serviceOwnerSub, nil, ""), 200, &invitations)
	if len(invitations.Invitations) != 1 || invitations.Invitations[0].TeamId != team.ID {
		t.Fatal("wrong invitation inventory")
	}
	member := f.call("POST", "/v1/invitations/accept", recipient.AccessToken, "", f.encode(map[string]any{"secret": invitation.Secret}))
	if member.Code != 200 {
		t.Fatalf("accept invitation: %d", member.Code)
	}
	serviceResult(t, f.teamCall("GET", list, serviceRecipientSub, nil, ""), 200, &members)
	if len(members.Memberships) != 2 {
		t.Fatal("accepted member not listed")
	}
	target := ""
	for _, membership := range members.Memberships {
		if membership.IdentityId == recipient.Identity.Identity.Id {
			target = membership.Id
		}
	}
	serviceProblem(t, f.teamCall("PATCH", list+"/"+ownerID, serviceRecipientSub, map[string]any{"role": "owner"}, ""), 403, authorityv1.Forbidden)
	serviceResult(t, f.teamCall("PATCH", list+"/"+target, serviceOwnerSub, map[string]any{"role": "admin"}, ""), 200, nil)
	serviceProblem(t, f.teamCall("DELETE", list+"/"+ownerID, serviceRecipientSub, nil, ""), 403, authorityv1.Forbidden)
	serviceResult(t, f.teamCall("DELETE", list+"/"+target, serviceOwnerSub, nil, ""), 204, nil)
	serviceProblem(t, f.teamCall("GET", list, serviceRecipientSub, nil, ""), 404, authorityv1.NotFound)
	body["member_slug"] = "another-person"
	serviceResult(t, f.teamCall("POST", base+"/invitations", serviceOwnerSub, body, "revocable-invitation"), 201, &invitation)
	serviceResult(t, f.teamCall("DELETE", base+"/invitations/"+invitation.Invitation.Id, serviceOwnerSub, nil, ""), 204, nil)
	serviceResult(t, f.teamCall("DELETE", base+"/invitations/"+invitation.Invitation.Id, serviceOwnerSub, nil, ""), 204, nil)
	serviceResult(t, f.teamCall("POST", "/v1/service/teams", serviceOwnerSub, map[string]any{"display_name": "dashboard-created"}, "create-team"), 201, nil)
	serviceResult(t, f.teamCall("POST", "/v1/service/teams", serviceOwnerSub, map[string]any{"display_name": "dashboard-created"}, "create-team"), 201, nil)
}

func TestIntegrationWebsiteInvitationAssignsAvailableHandle(t *testing.T) {
	f, _, _, team := serviceActorTeamFixture(t)
	path := "/v1/service/teams/" + team.ID + "/invitations"
	body := map[string]any{
		"initial_role": "member", "expires_at": f.now.Add(7 * 24 * time.Hour),
		"email_restriction": "Alex@example.test",
	}
	var first, retry, second authorityv1.WebsiteInvitationSecret
	serviceResult(t, f.teamCall("POST", path, serviceOwnerSub, body, "automatic-first"), 201, &first)
	serviceResult(t, f.teamCall("POST", path, serviceOwnerSub, body, "automatic-first"), 201, &retry)
	if first.Invitation.MemberSlug != "alex" || first.Invitation.InitialRole != "member" ||
		first.EmailDelivery != "not_requested" || retry.Secret != first.Secret || retry.Invitation.Id != first.Invitation.Id ||
		retry.Invitation.MemberSlug != first.Invitation.MemberSlug || retry.EmailDelivery != first.EmailDelivery {
		t.Fatal("automatic invitation or exact retry changed handle, role, or delivery")
	}
	body["email_restriction"] = "alex@another.example"
	serviceResult(t, f.teamCall("POST", path, serviceOwnerSub, body, "automatic-second"), 201, &second)
	if second.Invitation.MemberSlug == first.Invitation.MemberSlug || second.Invitation.MemberSlug == "" {
		t.Fatal("automatic handle did not resolve a reservation collision")
	}
	body["member_slug"] = first.Invitation.MemberSlug
	serviceProblem(t, f.teamCall("POST", path, serviceOwnerSub, body, "explicit-collision"), 409, authorityv1.Conflict)
}
