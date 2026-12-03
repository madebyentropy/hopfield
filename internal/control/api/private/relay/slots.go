package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"

	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/naming"
	"github.com/madebyentropy/tnl/internal/region"
	"github.com/madebyentropy/tnl/internal/serverhttp"
)

// the HTTP boundary turns a slot credential into an exact registration. only
// the public registration fields, never the credential, enter request context.
type slot struct {
	ServiceID              string `json:"service_id"`
	RelayID                string `json:"relay_id"`
	Hostname               string `json:"hostname"`
	RelayAddress           string `json:"relay_address"`
	InternalAddress        string `json:"internal_address"`
	ConnectorAddress       string `json:"connector_address,omitempty"`
	ConnectorTLSServerName string `json:"connector_tls_server_name,omitempty"`
	runID                  string
	registrationDigest     [32]byte
}

type Slots struct {
	entries    map[serverhttp.BearerSecrets]slot
	enrollment map[serverhttp.BearerSecrets]enrollmentService
}
type slotContext struct{}

var errEmptySlots = errors.New("at least one relay slot is required")

func validSlotAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	n, portErr := strconv.ParseUint(port, 10, 16)
	return err == nil && host != "" && portErr == nil && n != 0 && strconv.FormatUint(n, 10) == port
}

func ParseSlots(data []byte, cluster serverhttp.BearerSecrets) (Slots, error) {
	var entries []struct {
		slot
		Credential string `json:"credential"`
		Enrollment bool   `json:"enrollment,omitempty"`
		Region     string `json:"region,omitempty"`
	}
	invalid := func(err error) (Slots, error) {
		return Slots{}, failure.Wrap("configure relay slots", failure.ServerConfigInvalid, err)
	}
	if err := json.Unmarshal(data, &entries); err != nil {
		return invalid(err)
	}
	if len(entries) == 0 {
		return invalid(errEmptySlots)
	}
	slots := Slots{entries: make(map[serverhttp.BearerSecrets]slot), enrollment: make(map[serverhttp.BearerSecrets]enrollmentService)}
	for _, e := range entries {
		host, err := naming.CanonicalizeHostname(e.Hostname)
		if err != nil {
			return invalid(err)
		}
		if e.Enrollment {
			addressHost, _, _ := net.SplitHostPort(e.RelayAddress)
			if !serverhttp.ValidIdentifiers(e.ServiceID) || host != e.Hostname ||
				!validSlotAddress(e.RelayAddress) || addressHost != host || !region.ID(e.Region).Valid() ||
				e.RelayID != "" || e.InternalAddress != "" || e.ConnectorAddress != "" || e.ConnectorTLSServerName != "" ||
				cluster.Matches(e.Credential) {
				return invalid(errors.New("relay enrollment needs a service, region, hostname and distinct credential"))
			}
			secret, err := serverhttp.NewBearerSecrets(e.Credential, "")
			if err != nil {
				return invalid(err)
			}
			if _, exists := slots.enrollment[secret]; exists {
				return invalid(errors.New("relay enrollment credentials must be distinct"))
			}
			for _, existing := range slots.enrollment {
				if existing.ServiceID == e.ServiceID || existing.Hostname == e.Hostname || existing.RelayAddress == e.RelayAddress {
					return invalid(errors.New("relay enrollment services must be distinct"))
				}
			}
			slots.enrollment[secret] = newEnrollmentService(e.slot, e.Region, e.Credential)
			continue
		}
		if !serverhttp.ValidIdentifiers(e.ServiceID, e.RelayID) || host != e.Hostname || !validSlotAddress(e.InternalAddress) || !validSlotAddress(e.RelayAddress) || cluster.Matches(e.Credential) {
			return invalid(errors.New("relay slot needs its own credential and exact registration"))
		}
		if err := naming.ValidateRelayConnectorEndpoint(e.ConnectorAddress, e.ConnectorTLSServerName, e.Hostname); err != nil {
			return invalid(err)
		}
		secret, err := serverhttp.NewBearerSecrets(e.Credential, "")
		if err != nil {
			return invalid(err)
		}
		for key, existing := range slots.entries {
			// Multiple processes can serve one public relay service. Each still
			// owns a distinct process ID, private address and credential.
			if key == secret || (e.Hostname == existing.Hostname) != (e.ServiceID == existing.ServiceID) || (e.RelayAddress == existing.RelayAddress) != (e.ServiceID == existing.ServiceID) || e.RelayID == existing.RelayID || e.InternalAddress == existing.InternalAddress {
				return invalid(errors.New("relay slots must have distinct credentials, identities and addresses"))
			}
		}
		slots.entries[secret] = e.slot
	}
	for secret, enrollment := range slots.enrollment {
		if _, exists := slots.entries[secret]; exists {
			return invalid(errors.New("relay enrollment and process credentials must be distinct"))
		}
		for _, entry := range slots.entries {
			if entry.ServiceID == enrollment.ServiceID && (entry.Hostname != enrollment.Hostname || entry.RelayAddress != enrollment.RelayAddress) ||
				entry.ServiceID != enrollment.ServiceID && (entry.Hostname == enrollment.Hostname || entry.RelayAddress == enrollment.RelayAddress) {
				return invalid(errors.New("relay enrollment conflicts with a configured service"))
			}
		}
	}
	return slots, nil
}

func (s Slots) authenticate(r *http.Request) (*http.Request, bool) {
	if authenticated, ok := s.authenticateEnrollment(r); ok {
		return authenticated, true
	}
	for secret, slot := range s.entries {
		if secret.Authenticate(r.Header) {
			return r.WithContext(context.WithValue(r.Context(), slotContext{}, slot)), true
		}
	}
	if authenticated, ok := s.authenticateProcessCredential(r); ok {
		return authenticated, true
	}
	return nil, false
}

func allowedRun(ctx context.Context, run string) bool {
	s, scoped := ctx.Value(slotContext{}).(slot)
	return !scoped || s.runID == "" || s.runID == run
}

func allowedSlot(ctx context.Context, service, id string) bool {
	s, scoped := ctx.Value(slotContext{}).(slot)
	return !scoped || s.ServiceID == service && s.RelayID == id
}

func allowedProcess(ctx context.Context, id string) bool {
	s, scoped := ctx.Value(slotContext{}).(slot)
	return !scoped || s.RelayID == id
}

func slotDenied() error {
	return serverhttp.NewProblemError(http.StatusForbidden, "unauthenticated", "relay credential does not authorize this slot")
}
