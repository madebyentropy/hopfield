package state_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	controlingress "github.com/madebyentropy/tnl/internal/control/api/private/ingress"
	controlprocess "github.com/madebyentropy/tnl/internal/control/api/private/process"
	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/ingress"
	"github.com/madebyentropy/tnl/internal/transport/controlauth"
	ingressv1 "github.com/madebyentropy/tnl/pkg/api/control/private/ingress/v1"
	processv1 "github.com/madebyentropy/tnl/pkg/api/control/private/process/v1"
)

func TestLoadCadence(t *testing.T) {
	controlstate.RunCadenceLoad(t, func(database *controlstate.Database, now func() time.Time) (ingress.ControlClient, error) {
		const secret = "cadence-load-cluster-secret-0123456789"
		processes, err := controlprocess.Parse([]byte(`[{"role":"ingress","region":"local","pool_id":"ingress-a","credential":"` + secret + `"}]`))
		if err != nil {
			return nil, err
		}
		handler, err := controlingress.NewHandler(controlingress.Config{
			Store: database, Processes: processes, LeaseDuration: 30 * time.Second, Now: now,
		})
		if err != nil {
			return nil, err
		}
		var mu sync.Mutex
		requests := make(map[string]int64)
		started := time.Now()
		enrollment, err := controlprocess.NewHandler(processes, database, nil)
		if err != nil {
			return nil, err
		}
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests[r.Method+" "+r.URL.Path]++
			mu.Unlock()
			if r.URL.Path == "/internal/v1/processes/enroll" {
				enrollment.ServeHTTP(w, r)
			} else {
				handler.ServeHTTP(w, r)
			}
		}))
		t.Cleanup(func() {
			// RunCadenceLoad joins the controllers before returning. closing the
			// server joins any remaining HTTP handlers before reading the counts.
			server.Close()
			elapsed := time.Since(started)
			mu.Lock()
			defer mu.Unlock()
			var registrations, enrollments, renewals, total int64
			var renewalPaths int
			for path, count := range requests {
				total += count
				switch {
				case path == "POST /internal/v1/processes/enroll":
					enrollments += count
				case path == "POST /internal/v1/ingresses/register":
					registrations += count
				case strings.HasPrefix(path, "POST /internal/v1/ingresses/") && strings.HasSuffix(path, "/renew"):
					renewals += count
					renewalPaths++
				default:
					t.Errorf("quiet ingress fleet made an unexpected control request: %s calls=%d", path, count)
				}
			}
			// service updates and relay recovery must not introduce per-service
			// polling or re-register a healthy ingress. the upper bound depends
			// only on the 10s lease cadence, not on the saved service count.
			maximumRenewals := int64(elapsed/(10*time.Second)) + 1
			if enrollments != 1 || registrations != 1 || renewalPaths != 1 || renewals < 1 || renewals > maximumRenewals {
				t.Errorf("quiet ingress fleet HTTP counts: registrations=%d renewal_paths=%d renewals=%d maximum=%d elapsed=%s",
					registrations, renewalPaths, renewals, maximumRenewals, elapsed)
			}
			t.Logf("cadence_http_requests=%d registrations=%d renewals=%d elapsed=%s", total, registrations, renewals, elapsed)
		})
		httpClient := server.Client()
		httpClient.Timeout = 30 * time.Second
		auth, err := controlauth.New(server.URL, secret, httpClient)
		if err != nil {
			return nil, err
		}
		generated, err := ingressv1.NewClientWithResponses(server.URL,
			ingressv1.WithHTTPClient(auth))
		if err != nil {
			return nil, err
		}
		client, err := ingress.NewHTTPControlClient(generated)
		if err != nil {
			return nil, err
		}
		return cadenceClient{HTTPControlClient: client, auth: auth}, nil
	})
}

type cadenceClient struct {
	*ingress.HTTPControlClient
	auth *controlauth.Client
}

func (c cadenceClient) RegisterIngress(ctx context.Context, registration ingressv1.IngressRegistration) (ingressv1.IngressLease, error) {
	var request processv1.ProcessEnrollmentRequest
	if err := request.FromIngressProcessEnrollment(processv1.IngressProcessEnrollment{Role: processv1.Ingress, Registration: registration}); err != nil {
		return ingressv1.IngressLease{}, err
	}
	result, err := c.auth.Enroll(ctx, request)
	if err != nil {
		return ingressv1.IngressLease{}, err
	}
	registration.ServicePortRanges = result.ServicePortRanges
	return c.HTTPControlClient.RegisterIngress(ctx, registration)
}
