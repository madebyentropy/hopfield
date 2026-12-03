package process

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/naming"
	"github.com/madebyentropy/tnl/internal/naming/tcpport"
	"github.com/madebyentropy/tnl/internal/observability/operatorlog"
	"github.com/madebyentropy/tnl/internal/serverhttp"
	ingressv1 "github.com/madebyentropy/tnl/pkg/api/control/private/ingress/v1"
	processv1 "github.com/madebyentropy/tnl/pkg/api/control/private/process/v1"
)

type PortStore interface {
	ReadIngressServicePorts(context.Context, string) ([]tcpport.Range, error)
}

type handler struct {
	registry Registry
	store    PortStore
	mux      *http.ServeMux
	report   func(error)
}

func NewHandler(registry Registry, store PortStore, report func(error)) (*handler, error) {
	if len(registry.keys) == 0 || store == nil {
		return nil, errors.New("process enrollment requires keys and a port inventory store")
	}
	if report == nil {
		report = func(err error) { operatorlog.Report("enroll process", failure.ServerAPIInternal, "", err) }
	}
	h := &handler{registry: registry, store: store, mux: http.NewServeMux(), report: report}
	processv1.HandlerWithOptions(h, processv1.StdHTTPServerOptions{BaseRouter: h.mux})
	return h, nil
}

func (h *handler) MatchedPattern(r *http.Request) string {
	_, pattern := h.mux.Handler(r)
	return pattern
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	h.mux.ServeHTTP(w, r)
}

func (h *handler) EnrollProcess(w http.ResponseWriter, r *http.Request) {
	var key *enrollmentKey
	for index := range h.registry.keys {
		if h.registry.keys[index].secret.Authenticate(r.Header) {
			key = &h.registry.keys[index]
			break
		}
	}
	if key == nil {
		w.Header().Set("WWW-Authenticate", "Bearer")
		serverhttp.WriteProblem(w, http.StatusUnauthorized, "unauthenticated", "a scoped process enrollment credential is required", "")
		return
	}
	var raw json.RawMessage
	if !serverhttp.DecodeJSONLimited(w, r, &raw, 8192) {
		return
	}
	var request processv1.ProcessEnrollmentRequest
	if json.Unmarshal(raw, &request) != nil {
		h.invalid(w)
		return
	}
	role, err := request.Discriminator()
	if err != nil || role != key.entry.Role {
		serverhttp.WriteError(w, r, Denied(), h.report, "Process enrollment failed")
		return
	}
	scope := scope{Role: role, Region: key.entry.Region}
	result := processv1.ProcessEnrollment{ServicePortRanges: []ingressv1.ServicePortRange{}}
	switch role {
	case "ingress":
		var body processv1.IngressProcessEnrollment
		if decodeStrict(raw, &body) != nil {
			h.invalid(w)
			return
		}
		registration := body.Registration
		scope.ProcessID, scope.RunID, scope.GroupID = registration.IngressId, registration.IngressRunId, registration.IngressPoolId
		if registration.Region != scope.Region || !key.permits(scope) {
			serverhttp.WriteError(w, r, Denied(), h.report, "Process enrollment failed")
			return
		}
		if registration.ProtocolVersion <= 0 || registration.ConnectionCapacity <= 0 || registration.ServicePortRanges == nil || len(registration.ServicePortRanges) != 0 {
			h.invalid(w)
			return
		}
		ports, err := h.store.ReadIngressServicePorts(r.Context(), scope.GroupID)
		switch {
		case errors.Is(err, controlstate.ErrIngressPoolInvalid):
			err = serverhttp.NewProblemError(http.StatusNotFound, "not_found", "Ingress pool does not exist")
		case errors.Is(err, controlstate.ErrIngressPoolUnavailable):
			err = serverhttp.NewProblemError(http.StatusServiceUnavailable, "internal", "Ingress pool port policy is not initialized")
		}
		if serverhttp.WriteError(w, r, err, h.report, "Read ingress port inventory failed") {
			return
		}
		for _, port := range ports {
			result.ServicePortRanges = append(result.ServicePortRanges, ingressv1.ServicePortRange{First: port.First, Last: port.Last})
		}
		registration.ServicePortRanges = result.ServicePortRanges
		scope.RegistrationDigest = registrationDigest(registration)
	case "relay":
		var body processv1.RelayProcessEnrollment
		if decodeStrict(raw, &body) != nil {
			h.invalid(w)
			return
		}
		registration := body.Registration
		scope.ProcessID, scope.RunID, scope.GroupID, scope.Hostname = registration.RelayId, registration.RelayRunId, registration.RelayServiceId, registration.TlsServerName
		scope.RelayAddress = registration.RelayAddress
		if registration.Region != scope.Region || !key.permits(scope) {
			serverhttp.WriteError(w, r, Denied(), h.report, "Process enrollment failed")
			return
		}
		if registration.PeerSigningPublicKey == nil || registration.ProtocolVersion <= 0 || registration.ConnectionCapacity <= 0 || registration.StreamCapacity <= 0 ||
			!serverhttp.ValidIdentifiers(registration.InternalRelayAddress) ||
			naming.ValidateRelayConnectorEndpoint(registration.ConnectorAddress, registration.ConnectorTlsServerName, registration.TlsServerName) != nil {
			h.invalid(w)
			return
		}
		scope.RegistrationDigest = registrationDigest(registration)
	default:
		h.invalid(w)
		return
	}
	result.Credential, err = key.credential(scope)
	if serverhttp.WriteError(w, r, err, h.report, "Process enrollment failed") {
		return
	}
	serverhttp.WriteJSON(w, http.StatusOK, result)
}

func (h *handler) invalid(w http.ResponseWriter) {
	serverhttp.WriteProblem(w, http.StatusBadRequest, "invalid_request", "Process enrollment registration is invalid", "")
}
