// Package relayservices configures test relay services and their ingress scopes.
package relayservices

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/madebyentropy/tnl/internal/control/api/private/process"
	"github.com/madebyentropy/tnl/internal/naming/tcpport"
	ingressv1 "github.com/madebyentropy/tnl/pkg/api/control/private/ingress/v1"
	processv1 "github.com/madebyentropy/tnl/pkg/api/control/private/process/v1"
	relayv1 "github.com/madebyentropy/tnl/pkg/api/control/private/relay/v1"
)

const Forwarding = "test-private-forwarding-credential-0123456789"

func Credential(service string) string { return "test-process-enrollment-credential-" + service }
func IngressCredential(region string) string {
	if region == "local" {
		return "0123456789abcdef0123456789abcdef"
	}
	return Credential("ingress-" + region)
}

type Service struct {
	ID       string
	Region   string
	Hostname string
	Address  string
}

func New(service, region, hostname, address string) Service {
	return Service{service, region, hostname, address}
}

func Data(t *testing.T, services ...Service) []byte {
	t.Helper()
	var entries []process.Entry
	seen := map[string]Service{}
	regions := map[string]bool{}
	for _, service := range services {
		if previous, ok := seen[service.ID]; ok {
			if previous != service {
				t.Fatal("conflicting relay service", service.ID)
			}
			continue
		}
		seen[service.ID] = service
		if !regions[service.Region] {
			entries = append(entries, process.Entry{Role: "ingress", Region: service.Region,
				PoolID: "ingress-a", Credential: IngressCredential(service.Region)})
			regions[service.Region] = true
		}
		entries = append(entries, process.Entry{Role: "relay", ServiceID: service.ID, Region: service.Region,
			Hostname: service.Hostname, RelayAddress: service.Address, Credential: Credential(service.ID)})
	}
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func File(t *testing.T, services ...Service) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "process-enrollment.json")
	if err := os.WriteFile(path, Data(t, services...), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

type ports struct{}

func (ports) ReadIngressServicePorts(context.Context, string) ([]tcpport.Range, error) {
	return []tcpport.Range{{First: 20000, Last: 20015}}, nil
}

// Enroll uses the real control issuer without creating a serving lease.
func Enroll(t *testing.T, registry process.Registry, registration relayv1.RelayRegistration) string {
	t.Helper()
	return issue(t, registry, ports{}, Credential(registration.RelayServiceId),
		processv1.RelayProcessEnrollment{Role: processv1.Relay, Registration: registration}).Credential
}

func EnrollIngress(t *testing.T, registry process.Registry, store process.PortStore, registration ingressv1.IngressRegistration) processv1.ProcessEnrollment {
	t.Helper()
	return issue(t, registry, store, IngressCredential(registration.Region),
		processv1.IngressProcessEnrollment{Role: processv1.Ingress, Registration: registration})
}

func issue(t *testing.T, registry process.Registry, store process.PortStore, key string, body any) processv1.ProcessEnrollment {
	t.Helper()
	h, err := process.NewHandler(registry, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/internal/v1/processes/enroll", bytes.NewReader(data))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+key)
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request)
	var enrolled processv1.ProcessEnrollment
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &enrolled) != nil || enrolled.Credential == "" {
		t.Fatal("enroll relay fixture", response.Code, response.Body.String())
	}
	return enrolled
}
