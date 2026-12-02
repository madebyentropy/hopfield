package public

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

type deploymentRevocationErrors struct {
	DeploymentPublisherStore
	PublisherIdentityStore
	err      error
	machine  bool
	calls    int
	authUses int
}

func (s *deploymentRevocationErrors) AuthenticatePublisherAccess(_ context.Context, token, _ string, _ time.Time) (controlstate.PublisherIdentity, error) {
	if !s.machine || token != "pta_private-manager-token" {
		panic("revocation authenticated a different manager credential")
	}
	s.authUses++
	return controlstate.PublisherIdentity{ID: "manager", GrantID: "management",
		Scope: controlstate.PublisherScope{TeamID: "team_1", Kind: controlstate.DeploymentCredentialGrant}}, nil
}

func (s *deploymentRevocationErrors) RevokeDeploymentPublisher(_ context.Context, scope controlstate.DeploymentScope, deployment, publisher string, now time.Time) error {
	if scope.TeamID != "team_1" || scope.ProjectKey != "example" || deployment != "production" || publisher != "publisher" || now.IsZero() {
		panic("revocation lost its approved scope or target")
	}
	if s.machine {
		if scope.ActorID != "" || scope.AccessToken != "pta_private-manager-token" {
			panic("revocation replaced its manager credential with human authority")
		}
	} else if scope.ActorID != testControlReadPrincipal().identityID || scope.AccessToken != "" {
		panic("revocation replaced its current human manager")
	}
	s.calls++
	return s.err
}

func TestDeploymentPublisherRevocationHTTPKeepsIndependentFailures(t *testing.T) {
	fault := errors.New("private independent cleanup fault")
	type outcome struct {
		name   string
		err    error
		status int
		code   controlv1.ProblemCode
	}
	tests := []outcome{
		{"committed", nil, 204, ""},
		{"identity denied", controlstate.ErrPublisherIdentity, 401, controlv1.Unauthenticated},
		{"scope denied", controlstate.ErrDeploymentAccess, 403, controlv1.Forbidden},
		{"member denied", controlstate.ErrServiceAccess, 403, controlv1.Forbidden},
		{"company denied", errors.Join(controlstate.ErrServiceAccess, controlstate.ErrAuthorityAccess), 403, controlv1.Forbidden},
		{"publisher missing", controlstate.ErrDeploymentPublisherNotFound, 404, controlv1.NotFound},
		{"deployment missing", controlstate.ErrDeploymentNotFound, 404, controlv1.NotFound},
		{"lookup missing", pgx.ErrNoRows, 404, controlv1.NotFound},
		{"conflict", controlstate.ErrServiceConflict, 409, controlv1.Conflict},
		{"setup expired", controlstate.ErrPublisherEnrollment, 409, controlv1.Conflict},
		{"invalid", controlstate.ErrProjectConfigurationInvalid, 400, controlv1.InvalidRequest},
		{"project managed", controlstate.ErrProjectManaged, 409, controlv1.ProjectManaged},
		{"storage deadline", context.DeadlineExceeded, 503, controlv1.Unavailable},
		{"admission", controlstate.ErrPublicationAdmissionFull, 503, controlv1.Unavailable},
		{"canceled", context.Canceled, 500, controlv1.Internal},
	}
	for _, machine := range []bool{false, true} {
		for _, test := range tests {
			forms := []outcome{{"direct", test.err, test.status, test.code}}
			if test.err != nil {
				forms = append(forms,
					outcome{"wrapped", fmt.Errorf("operation: %w", test.err), test.status, test.code},
					outcome{"joined fault", errors.Join(test.err, fault), 500, controlv1.Internal},
					outcome{"rollback fault", &controlstate.RollbackFailure{OperationErr: test.err, RollbackErr: fault}, 500, controlv1.Internal})
			}
			for _, form := range forms {
				t.Run(fmt.Sprintf("machine=%t/%s/%s", machine, test.name, form.name), func(t *testing.T) {
					store := &deploymentRevocationErrors{err: form.err, machine: machine}
					authorizer := &recordingAuthorizer{principal: testControlReadPrincipal()}
					h := &handler{dependencies: Stores{DeploymentPublishers: store, PublisherIdentities: store}, authorizer: authorizer}
					request := httptest.NewRequest(http.MethodDelete, "/", nil)
					token := "private-human-token"
					if machine {
						token = "pta_private-manager-token"
					}
					request.Header.Set("Authorization", "Bearer "+token)
					response := httptest.NewRecorder()
					h.RevokeDeploymentPublisher(response, request, "example", "production", "publisher",
						controlv1.RevokeDeploymentPublisherParams{TeamId: "team_1"})
					if response.Code != form.status || store.calls != 1 {
						t.Fatal("deployment revocation lost its error or repeated a mutation", response.Code, store.calls, response.Body.String())
					}
					if machine && (store.authUses != 1 || len(authorizer.readTokens) != 0) ||
						!machine && (store.authUses != 0 || len(authorizer.readTokens) != 1) {
						t.Fatal("revocation mixed publisher and human manager authority")
					}
					if response.Header().Get("Cache-Control") != "no-store" {
						t.Fatal("revocation allowed caching an authority response")
					}
					if form.err == nil {
						if response.Body.Len() != 0 {
							t.Fatal("committed revocation changed its empty response")
						}
						return
					}
					var problem controlv1.Problem
					if err := json.Unmarshal(response.Body.Bytes(), &problem); err != nil || problem.Code != form.code {
						t.Fatal("deployment revocation changed its problem contract", err, response.Body.String())
					}
					if strings.Contains(response.Body.String(), "private") {
						t.Fatal("deployment revocation exposed a private credential or cause")
					}
					if (response.Header().Get("WWW-Authenticate") != "") != (form.status == 401) {
						t.Fatal("an independent deployment failure became a credential challenge")
					}
				})
			}
		}
	}
}
