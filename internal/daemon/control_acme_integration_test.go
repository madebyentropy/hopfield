package daemon

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestIntegrationControlStartsDuringACMEOutageAndRecoversIssuance(t *testing.T) {
	var unavailable atomic.Bool
	unavailable.Store(true)
	failed := make(chan struct{}, 1)
	f := newSplitPublishFixtureWithOptions(t, "acme-outage", splitPublishOptions{}, func(client *http.Client) {
		base := client.Transport
		client.Transport = splitACMERoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if unavailable.Load() {
				select {
				case failed <- struct{}{}:
				default:
				}
				return nil, errors.New("fixture CA unavailable")
			}
			return base.RoundTrip(r)
		})
	})
	// fixture startup includes api readiness, identity/session creation, service
	// creation, and private ingress/relay registration while the ca is unreachable.
	select {
	case <-failed:
	case <-time.After(10 * time.Second):
		t.Fatal("account reconciliation did not attempt the unavailable CA")
	}
	var unregistered bool
	if err := f.inspect.QueryRowContext(integrationOperationContext(t), `
		SELECT account_url IS NULL FROM control.acme_accounts WHERE directory_url=$1
	`, f.controlConfig.ACMEDirectoryURL).Scan(&unregistered); err != nil || !unregistered {
		t.Fatal("fresh account unexpectedly registered during outage", unregistered, err)
	}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ACME recovered")
	}))
	cleanupIntegrationHTTPServer(t, target, f.owner)
	quic, tcp := f.connectors()
	publisher := f.startPublisher(t, target.URL, quic, tcp)
	waitForIntegrationCondition(t, 10*time.Second, func(ctx context.Context) (bool, error) {
		var queued bool
		err := f.inspect.QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM control.acme_orders
				WHERE certificate_identifiers=ARRAY[$1]::text[] AND state='pending'
				AND attempts=0 AND work_owner IS NULL AND certificate_pem IS NULL)
		`, f.identity.hostname).Scan(&queued)
		return queued, err
	})
	unavailable.Store(false)
	ready := f.waitReady(t, publisher)
	response, body, err := f.visitor.requestURL(http.MethodGet, serviceHTTPAddress(ready), nil)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || string(body) != "ACME recovered" {
		t.Fatalf("recovered visitor response = %s, %q", response.Status, body)
	}
	assertIntegrationPublicURLCertificate(t, response, f.identity.hostname)
}

func TestIntegrationControlReplicaStartsWithStoredAccountDuringACMEOutage(t *testing.T) {
	f := newSplitPublishFixture(t, "acme-replica")
	waitForIntegrationCondition(t, 10*time.Second, func(ctx context.Context) (bool, error) {
		var registered bool
		err := f.inspect.QueryRowContext(ctx, `
			SELECT account_url IS NOT NULL FROM control.acme_accounts WHERE directory_url=$1
		`, f.controlConfig.ACMEDirectoryURL).Scan(&registered)
		return registered, err
	})
	failed := make(chan struct{}, 1)
	options := f.controlOptions
	options.acmeHTTPClient = &http.Client{Transport: splitACMERoundTripFunc(func(r *http.Request) (*http.Response, error) {
		select {
		case failed <- struct{}{}:
		default:
		}
		// remain in flight until this replica stops, proving owned cancellation.
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	options.listeners = runtimeListeners{
		control: serviceRuntimeListener(t, f.owner), privateControl: serviceRuntimeListener(t, f.owner), metrics: serviceRuntimeListener(t, f.owner),
	}
	cfg := f.controlConfig
	cfg.ControlListen = options.listeners.control.Addr().String()
	cfg.PrivateControlListen = options.listeners.privateControl.Addr().String()
	cfg.MetricsListen = options.listeners.metrics.Addr().String()
	replica := startIntegrationProcessWithOptions(t, cfg, options)
	waitForProcessReady(t, replica)
	select {
	case <-failed:
	case <-time.After(10 * time.Second):
		t.Fatal("replacement replica did not attempt ACME reconciliation")
	}
	// the other replica remains ready; neither api waits for this in-flight call.
	waitForProcessReady(t, f.control)
	stopIntegrationProcess(t, replica)
}
