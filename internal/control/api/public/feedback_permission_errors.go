package public

import (
	"context"
	"errors"
	"net/http"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/policy/authorization"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

func writeFeedbackProblem(ctx context.Context, w http.ResponseWriter, operation string, err error) {
	switch {
	case errors.Is(err, controlstate.ErrVisitorSignIn):
		writeProblem(w, 401, controlv1.Unauthenticated, "feedback requires sign-in; sign in and retry")
	case errors.Is(err, controlstate.ErrFeedbackAccess), errors.Is(err, controlstate.ErrPreviewAccess), errors.Is(err, controlstate.ErrServiceAccess), errors.Is(err, controlstate.ErrVisitorPermission), errors.Is(err, authorization.ErrForbidden):
		writeProblem(w, 403, controlv1.Forbidden, "feedback permission denied")
	case errors.Is(err, controlstate.ErrFeedbackInvalid):
		writeControlStateProblem(ctx, w, operation, err)
	default:
		writeUnavailableProblem(ctx, w, failure.Operation(operation), "feedback authorization is unavailable; retry", failure.ServerAuthorityUnavailable, err)
	}
}
