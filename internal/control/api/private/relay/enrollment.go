package relay

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/madebyentropy/tnl/internal/serverhttp"
	relayv1 "github.com/madebyentropy/tnl/pkg/api/control/private/relay/v1"
)

const processCredentialPrefix = "rpc1."
const maxProcessCredentialBytes = 12000

type enrollmentService struct {
	slot
	region     string
	signingKey [32]byte
}

type enrollmentContext struct{}

func newEnrollmentService(scope slot, region, secret string) enrollmentService {
	return enrollmentService{slot: scope, region: region, signingKey: sha256.Sum256([]byte("tnl:relay-process-credential:v1:" + secret))}
}

func (s Slots) authenticateEnrollment(r *http.Request) (*http.Request, bool) {
	// enrollment credentials never authenticate ordinary process operations.
	serviceID := ""
	if r.Method == http.MethodPost {
		const prefix = "/internal/v1/relay-services/"
		if rest, found := strings.CutPrefix(r.URL.Path, prefix); found {
			serviceID, _ = strings.CutSuffix(rest, "/enroll")
			if serviceID == rest || strings.Contains(serviceID, "/") {
				serviceID = ""
			}
		}
	}
	for secret, service := range s.enrollment {
		if serviceID == service.ServiceID && secret.Authenticate(r.Header) {
			return r.WithContext(context.WithValue(r.Context(), enrollmentContext{}, service)), true
		}
	}
	return nil, false
}

func (s Slots) authenticateProcessCredential(r *http.Request) (*http.Request, bool) {
	headers := r.Header.Values("Authorization")
	if len(headers) != 1 {
		return nil, false
	}
	token, found := strings.CutPrefix(headers[0], "Bearer "+processCredentialPrefix)
	if !found || len(token) > maxProcessCredentialBytes {
		return nil, false
	}
	payload, signature, found := strings.Cut(token, ".")
	if !found {
		return nil, false
	}
	message, err := base64.RawURLEncoding.Strict().DecodeString(payload)
	if err != nil || base64.RawURLEncoding.EncodeToString(message) != payload {
		return nil, false
	}
	mac, err := base64.RawURLEncoding.Strict().DecodeString(signature)
	if err != nil || len(mac) != sha256.Size || base64.RawURLEncoding.EncodeToString(mac) != signature {
		return nil, false
	}
	for _, service := range s.enrollment {
		hash := hmac.New(sha256.New, service.signingKey[:])
		hash.Write([]byte(processCredentialPrefix))
		hash.Write([]byte(payload))
		if !hmac.Equal(mac, hash.Sum(nil)) {
			continue
		}
		var registration relayv1.RelayRegistration
		if json.Unmarshal(message, &registration) != nil || !service.permits(registration) {
			return nil, false
		}
		// even a process credential cannot issue another process credential.
		if strings.HasSuffix(r.URL.Path, "/enroll") {
			return nil, false
		}
		scope := registrationSlot(registration)
		scope.registrationDigest = sha256.Sum256(message)
		return r.WithContext(context.WithValue(r.Context(), slotContext{}, scope)), true
	}
	return nil, false
}

func (s enrollmentService) permits(r relayv1.RelayRegistration) bool {
	return r.RelayServiceId == s.ServiceID && r.Region == s.region &&
		r.TlsServerName == s.Hostname && r.RelayAddress == s.RelayAddress &&
		r.PeerSigningPublicKey != nil && r.ConnectorAddress != nil && r.ConnectorTlsServerName != nil
}

func registrationSlot(r relayv1.RelayRegistration) slot {
	return slot{ServiceID: r.RelayServiceId, RelayID: r.RelayId, runID: r.RelayRunId,
		Hostname: r.TlsServerName, RelayAddress: r.RelayAddress, InternalAddress: r.InternalRelayAddress,
		ConnectorAddress: valueOrEmpty(r.ConnectorAddress), ConnectorTLSServerName: valueOrEmpty(r.ConnectorTlsServerName)}
}

func allowedRegistration(ctx context.Context, r relayv1.RelayRegistration) bool {
	scope, scoped := ctx.Value(slotContext{}).(slot)
	if !scoped || scope.registrationDigest == [32]byte{} {
		return true
	}
	message, err := json.Marshal(r)
	return err == nil && sha256.Sum256(message) == scope.registrationDigest
}

func (s generatedServer) EnrollRelay(w http.ResponseWriter, r *http.Request, serviceID relayv1.RelayServiceID) {
	s.handler.enrollRelay(w, r, serviceID)
}

func (h *handler) enrollRelay(w http.ResponseWriter, r *http.Request, serviceID string) {
	service, ok := r.Context().Value(enrollmentContext{}).(enrollmentService)
	if !ok || service.ServiceID != serviceID {
		h.writeServiceError(w, r, slotDenied())
		return
	}
	var registration relayv1.RelayRegistration
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if !serverhttp.DecodeJSON(w, r, &registration) {
		return
	}
	if !service.permits(registration) {
		h.writeServiceError(w, r, slotDenied())
		return
	}
	ctx := context.WithValue(r.Context(), slotContext{}, registrationSlot(registration))
	if _, err := h.service.RegisterRelay(ctx, registration); h.writeServiceError(w, r, err) {
		return
	}
	message, err := json.Marshal(registration)
	if err != nil {
		h.writeServiceError(w, r, err)
		return
	}
	payload := base64.RawURLEncoding.EncodeToString(message)
	hash := hmac.New(sha256.New, service.signingKey[:])
	hash.Write([]byte(processCredentialPrefix))
	hash.Write([]byte(payload))
	credential := processCredentialPrefix + payload + "." + base64.RawURLEncoding.EncodeToString(hash.Sum(nil))
	serverhttp.WriteJSON(w, http.StatusOK, relayv1.RelayEnrollment{Credential: credential})
}
