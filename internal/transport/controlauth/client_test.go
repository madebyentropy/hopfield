package controlauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	ingressv1 "github.com/madebyentropy/tnl/pkg/api/control/private/ingress/v1"
	processv1 "github.com/madebyentropy/tnl/pkg/api/control/private/process/v1"
)

func TestEnrollmentJoinsConcurrentCallsAndRetainsOwnedInventory(t *testing.T) {
	const key = "test-enrollment-key-01234567890123456789"
	const token = "test-process-token-01234567890123456789"
	var enrollments, operations atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/processes/enroll" {
			if r.Header.Get("Authorization") != "Bearer "+key {
				t.Error("enrollment used another credential")
			}
			enrollments.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(processv1.ProcessEnrollment{Credential: token,
				ServicePortRanges: []ingressv1.ServicePortRange{{First: 20000, Last: 20015}}})
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("ordinary operation used another credential")
		}
		operations.Add(1)
		w.WriteHeader(204)
	}))
	defer server.Close()
	client, err := New(server.URL, key, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequestWithContext(t.Context(), "GET", server.URL+"/operation", nil)
	if _, err := client.Do(request); err == nil {
		t.Fatal("unenrolled process made an ordinary request")
	}
	var body processv1.ProcessEnrollmentRequest
	if err := body.FromIngressProcessEnrollment(processv1.IngressProcessEnrollment{Role: processv1.Ingress,
		Registration: ingressv1.IngressRegistration{IngressId: "ingress-1", IngressRunId: "run-1", ServicePortRanges: []ingressv1.ServicePortRange{}}}); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			result, err := client.Enroll(t.Context(), body)
			if err != nil {
				t.Error(err)
				return
			}
			if len(result.ServicePortRanges) != 1 || result.ServicePortRanges[0].First != 20000 {
				t.Error("caller changed another enrollment's inventory")
				return
			}
			result.ServicePortRanges[0].First = 30000
		})
	}
	workers.Wait()
	if enrollments.Load() != 1 {
		t.Fatal("concurrent callers enrolled more than once")
	}
	if request.Header.Get("Authorization") != "" {
		t.Fatal("client mutated caller request")
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if operations.Load() != 1 || request.Header.Get("Authorization") != "" {
		t.Fatal("operation did not retain request ownership")
	}
}

func TestEnrollmentRetriesAfterFailureButNeverChangesSuccessfulRun(t *testing.T) {
	var attempts int
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.WriteHeader(503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(processv1.ProcessEnrollment{Credential: "process-token-01234567890123456789012345", ServicePortRanges: []ingressv1.ServicePortRange{}})
	}))
	defer server.Close()
	client, err := New(server.URL, "test-key-01234567890123456789012345", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	var body processv1.ProcessEnrollmentRequest
	_ = body.FromIngressProcessEnrollment(processv1.IngressProcessEnrollment{Role: processv1.Ingress, Registration: ingressv1.IngressRegistration{IngressRunId: "run-1"}})
	if _, err := client.Enroll(t.Context(), body); err == nil {
		t.Fatal("failed enrollment succeeded")
	}
	if _, err := client.Enroll(t.Context(), body); err != nil {
		t.Fatal(err)
	}
	_ = body.FromIngressProcessEnrollment(processv1.IngressProcessEnrollment{Role: processv1.Ingress, Registration: ingressv1.IngressRegistration{IngressRunId: "run-2"}})
	if _, err := client.Enroll(context.Background(), body); err == nil || attempts != 2 {
		t.Fatal("successful client enrolled a different run")
	}
}
