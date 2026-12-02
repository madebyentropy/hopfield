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

type publisherRevocationErrors struct {
	publisherProtocolsStore
	err error
}

func (s *publisherRevocationErrors) RevokePublisherIdentity(_ context.Context, team, publisher, editor string, now time.Time) error {
	if team != "team_1" || publisher != "publisher" || editor != testControlReadPrincipal().identityID || now.IsZero() {
		panic("revocation lost its editor or target")
	}
	s.calls++
	return s.err
}

func (s *publisherRevocationErrors) RevokePublisherGrant(ctx context.Context, team, publisher, grant, editor string, now time.Time) error {
	if grant != "grant" {
		panic("revocation lost its grant")
	}
	return s.RevokePublisherIdentity(ctx, team, publisher, editor, now)
}

func TestPublisherRevocationHTTPKeepsIndependentFailures(t *testing.T) {
	fault := errors.New("private independent cleanup fault")
	for _, kind := range []string{"identity", "grant"} {
		for _, test := range []struct {
			name   string
			err    error
			status int
			code   controlv1.ProblemCode
		}{
			{"committed", nil, 204, ""},
			{"denied", controlstate.ErrPublisherIdentity, 401, controlv1.Unauthenticated},
			{"missing", pgx.ErrNoRows, 401, controlv1.Unauthenticated},
			{"conflict", controlstate.ErrAuthorityConflict, 409, controlv1.Conflict},
			{"project-managed grant", controlstate.ErrProjectManaged, 409, controlv1.ProjectManaged},
			{"storage deadline", fmt.Errorf("private storage: %w", context.DeadlineExceeded), 503, controlv1.Unavailable},
			{"admission", controlstate.ErrPublicationAdmissionFull, 503, controlv1.Unavailable},
			{"denied with fault", errors.Join(controlstate.ErrPublisherIdentity, fault), 500, controlv1.Internal},
			{"missing with fault", errors.Join(pgx.ErrNoRows, fault), 500, controlv1.Internal},
			{"conflict with fault", errors.Join(controlstate.ErrAuthorityConflict, fault), 500, controlv1.Internal},
			{"project-managed grant with fault", errors.Join(controlstate.ErrProjectManaged, fault), 500, controlv1.Internal},
			{"denied with rollback", &controlstate.RollbackFailure{OperationErr: controlstate.ErrPublisherIdentity, RollbackErr: fault}, 500, controlv1.Internal},
			{"deadline with rollback", &controlstate.RollbackFailure{OperationErr: context.DeadlineExceeded, RollbackErr: fault}, 500, controlv1.Internal},
			{"canceled with rollback", &controlstate.RollbackFailure{OperationErr: context.Canceled, RollbackErr: fault}, 500, controlv1.Internal},
			{"admission with fault", errors.Join(controlstate.ErrPublicationAdmissionFull, fault), 500, controlv1.Internal},
		} {
			t.Run(kind+"/"+test.name, func(t *testing.T) {
				store := &publisherRevocationErrors{err: test.err}
				h := &handler{dependencies: Stores{PublisherIdentities: store}, authorizer: &recordingAuthorizer{principal: testControlReadPrincipal()}}
				request := httptest.NewRequest(http.MethodDelete, "/", nil)
				request.Header.Set("Authorization", "Bearer private-editor-token")
				response := httptest.NewRecorder()
				if kind == "identity" {
					h.RevokePublisherIdentity(response, request, "publisher", controlv1.RevokePublisherIdentityParams{TeamId: "team_1"})
				} else {
					h.RevokePublisherGrant(response, request, "publisher", "grant", controlv1.RevokePublisherGrantParams{TeamId: "team_1"})
				}
				if response.Code != test.status || store.calls != 1 {
					t.Fatal("revocation lost its status or repeated a mutation", response.Code, store.calls, response.Body.String())
				}
				if test.err == nil {
					if response.Body.Len() != 0 {
						t.Fatal("successful revocation changed its empty response")
					}
					return
				}
				var problem controlv1.Problem
				if err := json.Unmarshal(response.Body.Bytes(), &problem); err != nil || problem.Code != test.code {
					t.Fatal("revocation changed its problem contract", err, response.Body.String())
				}
				if strings.Contains(response.Body.String(), "private") {
					t.Fatal("revocation disclosed a private failure or credential")
				}
				if (response.Header().Get("WWW-Authenticate") != "") != (test.status == 401) {
					t.Fatal("independent revocation failure became a credential challenge")
				}
			})
		}
	}
}
