package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	relayv1 "github.com/madebyentropy/tnl/pkg/api/control/private/relay/v1"
)

func TestEnrollingClientSeparatesAuthorityAndProcessCredentials(t *testing.T) {
	const authorityCredential = "service-authority-private-0123456789"
	const processCredential = "exact-process-private-01234567890123456789"
	var enrollments, registrations atomic.Int32
	var expected relayv1.RelayRegistration
	control := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+processCredential {
			t.Error("control received another credential")
			w.WriteHeader(401)
			return
		}
		var body relayv1.RelayRegistration
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.RelayRunId != expected.RelayRunId {
			t.Error("control did not receive the enrolled process run", err)
		}
		registrations.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(relayv1.RelayLease{})
	}))
	defer control.Close()
	authority := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+authorityCredential || r.Method != "POST" {
			t.Error("authority did not receive its own enrollment credential")
			w.WriteHeader(401)
			return
		}
		enrollments.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(relayv1.RelayEnrollment{Credential: processCredential})
	}))
	defer authority.Close()
	client, err := NewEnrollingHTTPControlClient(control.URL, control.Client(), authority.URL, authorityCredential, authority.Client())
	if err != nil {
		t.Fatal(err)
	}
	expected = relayv1.RelayRegistration{RelayId: "node-1", RelayRunId: "run-1"}
	for range 2 {
		if _, err := client.RegisterRelay(t.Context(), expected); err != nil {
			t.Fatal(err)
		}
	}
	if enrollments.Load() != 1 || registrations.Load() != 2 {
		t.Fatal("registration retries did not reuse exact-process authority")
	}
	expected.RelayRunId = "run-2"
	if _, err := client.RegisterRelay(t.Context(), expected); err == nil || enrollments.Load() != 1 || registrations.Load() != 2 {
		t.Fatal("same client enrolled a different process run")
	}
}

func TestEnrollingClientRejectsRedirectsAndUnboundedCredentials(t *testing.T) {
	for _, response := range []string{"redirect", "oversized", "empty", "denied"} {
		t.Run(response, func(t *testing.T) {
			targetCalls := 0
			target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetCalls++ }))
			defer target.Close()
			authority := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch response {
				case "redirect":
					http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
				case "oversized":
					_, _ = w.Write([]byte(strings.Repeat("x", 16385)))
				case "empty":
					_, _ = w.Write([]byte(`{"credential":""}`))
				case "denied":
					w.WriteHeader(http.StatusForbidden)
				}
			}))
			defer authority.Close()
			client, err := NewEnrollingHTTPControlClient(target.URL, target.Client(), authority.URL, "service-secret", authority.Client())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.RegisterRelay(context.Background(), relayv1.RelayRegistration{}); err == nil || targetCalls != 0 {
				t.Fatal("invalid enrollment reached a control endpoint", err, targetCalls)
			}
		})
	}
}
