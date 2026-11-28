package public

import (
	"context"
	"net/http"

	"github.com/madebyentropy/tnl/internal/observability"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

// existing run renewals and cleanup remain available during process drain.
// new assignment/run creation checks the local process gate before state work.
func (h *handler) acceptingNewWork(ctx context.Context, w http.ResponseWriter) bool {
	if h.config.AcceptingNewWork != nil && !h.config.AcceptingNewWork() {
		observability.DrainingRequest(ctx)
		w.Header().Set("Retry-After", "1")
		writeProblem(w, http.StatusServiceUnavailable, controlv1.Unavailable, "control is draining; retry another control process")
		return false
	}
	return true
}
