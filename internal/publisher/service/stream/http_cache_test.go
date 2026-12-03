package stream_test

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/config"
	"github.com/madebyentropy/tnl/internal/policy/applicationlimits"
	"github.com/madebyentropy/tnl/internal/publisher/httpcache"
	servicestream "github.com/madebyentropy/tnl/internal/publisher/service/stream"
	"github.com/madebyentropy/tnl/internal/transport/httpstream"
)

func TestConnectorHTTPCacheSharedAcrossStreamsAfterAdmission(t *testing.T) {
	certificates := serviceCertificates(t)
	const host = "web.production.storefront.example.test"
	var forwarded, checks, hooks atomic.Int32
	var replaced atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
		w.Header().Set("Cache-Control", "max-age=60")
		_, _ = io.WriteString(w, "app")
	}))
	defer target.Close()
	budget, _ := httpcache.NewBudget(httpcache.DefaultProcessBytes)
	cache, err := httpcache.New(applicationlimits.HTTPCache{Enabled: true}, budget)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	server := servicestream.Stream{Protocol: config.ProtocolHTTP, Hostname: host, Target: strings.TrimPrefix(target.URL, "http://"),
		HTTPCache: cache, TLS: &tls.Config{Certificates: []tls.Certificate{certificates.server}},
		HTTPResponseHooks: httpstream.ResponseHooks{Observe: func(*http.Response) error { hooks.Add(1); return nil }},
		AdmitRequest: func(*http.Request) error {
			if replaced.Load() {
				return errors.New("app owner replaced")
			}
			return nil
		},
		Visitor: servicestream.ConnectorVisitor{Admission: servicestream.AdmissionFixture{Check: func(context.Context) (servicestream.Decision, error) {
			checks.Add(1)
			return servicestream.Decision{Allowed: true, ValidUntil: time.Now().Add(time.Minute)}, nil
		}}}}
	address := managedPublisherListener(t, server)
	for i := range 3 {
		transport := &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{RootCAs: certificates.roots, ServerName: host}}
		client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
		response, err := client.Get("https://" + address + "/")
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		transport.CloseIdleConnections()
		if readErr != nil || string(body) != "app" || response.StatusCode != 200 {
			t.Fatal("connector cache changed app response", response.Status, string(body), readErr)
		}
		if i > 0 && response.Header.Get("Cache-Status") != "tnl; hit" {
			t.Fatal("separate connector streams did not share cache", response.Header)
		}
	}
	if forwarded.Load() != 1 || hooks.Load() != 3 || checks.Load() < 6 {
		t.Fatal("cache bypassed connector admission or response hooks", forwarded.Load(), hooks.Load(), checks.Load())
	}
	replaced.Store(true)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: certificates.roots, ServerName: host}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	response, err := client.Get("https://" + address + "/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != 503 || forwarded.Load() != 1 || response.Header.Get("Cache-Status") != "" {
		t.Fatal("cache bypassed app owner replacement", response.Status, forwarded.Load())
	}
}
