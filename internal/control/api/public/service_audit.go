package public

import (
	"context"
	"net/http"
	"time"

	"github.com/madebyentropy/tnl/internal/control/reporting"
	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/observability/operatorlog"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

type serviceAuditStore interface {
	ListServiceAudit(context.Context, string, string, controlstate.ServiceAuditFilter, time.Time) (controlstate.ServiceAuditPage, error)
}

func serviceAuditError(ctx context.Context, w http.ResponseWriter, err error) {
	if ctx.Err() != nil {
		if !failure.Only(err, context.Canceled) && !failure.Only(err, context.DeadlineExceeded) {
			operatorlog.ReportContext(ctx, "service audit", failure.ServerAPIInternal, "", err)
		}
		return
	}
	switch {
	case failure.Only(err, reporting.ErrFull) || failure.Only(err, reporting.ErrClosed):
		w.Header().Set("Retry-After", "1")
		writeProblem(w, http.StatusServiceUnavailable, controlv1.Unavailable, "control reporting capacity is unavailable")
	case failure.Only(err, serviceaudit.ErrInvalid):
		writeProblem(w, 400, controlv1.InvalidRequest, "invalid service audit request")
	case failure.Only(err, controlstate.ErrServiceAuditAccess):
		writeProblem(w, 403, controlv1.Forbidden, "service audit access denied")
	case failure.Only(err, controlstate.ErrServiceAccess):
		writeBearerProblem(w)
	default:
		writeControlStateProblem(ctx, w, "service audit", err)
	}
}

func (h *handler) ListServiceAudit(w http.ResponseWriter, r *http.Request, team string, p controlv1.ListServiceAuditParams) {
	principal, ok := h.authorizeReads(w, r)
	if !ok {
		return
	}
	store, ok := h.dependencies.ServiceAudit, h.dependencies.ServiceAudit != nil
	if !ok {
		writeProblem(w, 503, controlv1.Unavailable, "service audit is unavailable")
		return
	}
	f := controlstate.ServiceAuditFilter{Since: p.Since}
	if p.ServiceId != nil {
		f.ServiceID = *p.ServiceId
	}
	if p.Service != nil {
		f.Service = *p.Service
	}
	if p.After != nil {
		f.After = *p.After
	}
	if p.Limit != nil {
		f.Limit = *p.Limit
		if f.Limit < 1 {
			serviceAuditError(r.Context(), w, serviceaudit.ErrInvalid)
			return
		}
	}
	page, err := store.ListServiceAudit(r.Context(), team, principal.identityID, f, time.Now().UTC())
	if err != nil {
		serviceAuditError(r.Context(), w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, page)
}

func (h *handler) ReportServiceRunObservations(w http.ResponseWriter, r *http.Request, serviceID controlv1.ServiceID, runID controlv1.ServiceRunID) {
	w.Header().Set("Cache-Control", "no-store")
	var body struct {
		RunNumber int64                      `json:"run_number,string"`
		Events    []serviceaudit.Observation `json:"events"`
	}
	if decodeJSONLimited(w, r, &body, serviceaudit.MaxPayloadBytes) != nil || body.RunNumber < 1 {
		serviceAuditError(r.Context(), w, serviceaudit.ErrInvalid)
		return
	}
	token, ok := requestBearerToken(r)
	if !ok {
		writeBearerProblem(w)
		return
	}
	store, ok := h.dependencies.ServiceObservations, h.dependencies.ServiceObservations != nil
	if !ok {
		writeProblem(w, 503, controlv1.Unavailable, "service audit is unavailable")
		return
	}
	result, err := store.IngestServiceRunObservations(r.Context(), serviceID, runID, token, body.RunNumber, serviceaudit.Batch{Events: body.Events}, time.Now().UTC())
	if err != nil {
		serviceAuditError(r.Context(), w, err)
		return
	}
	writeJSON(w, 200, result)
}
