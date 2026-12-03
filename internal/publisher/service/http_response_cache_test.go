package service

import (
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/policy/applicationlimits"
	"github.com/madebyentropy/tnl/internal/publisher/httpaccess"
	"github.com/madebyentropy/tnl/internal/publisher/httpcache"
	"github.com/madebyentropy/tnl/internal/publisher/requestlimit"
	servicestream "github.com/madebyentropy/tnl/internal/publisher/service/stream"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

func TestServiceHTTPCacheRetainsAuthorizationAndRequestLimits(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		for _, inline := range []bool{false, true} {
			t.Run(fmt.Sprintf("h2=%t/inline=%t", h2, inline), func(t *testing.T) {
				budget, err := httpcache.NewBudget(httpcache.DefaultProcessBytes)
				if err != nil {
					t.Fatal(err)
				}
				cache, err := httpcache.New(applicationlimits.HTTPCache{Enabled: true}, budget)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(cache.Close)
				var forwarded atomic.Int32
				client, policy, update, token := serviceHTTPConfiguredFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					forwarded.Add(1)
					if r.Header.Get(httpaccess.VisitorTokenHeader) != "" || len(r.Cookies()) != 0 {
						t.Error("tnl credentials reached app or cache")
					}
					w.Header().Set("Cache-Control", "public, max-age=60")
					_, _ = io.WriteString(w, "app")
				}), h2, inline, func(f *HTTP) {
					f.Requests, err = requestlimit.NewHTTP(&controlv1.ProjectHTTPApplicationLimits{Total: new(2)})
					if err != nil {
						t.Fatal(err)
					}
				}, func(target *servicestream.HTTPTarget) { target.Cache = cache })
				get := func(credential bool) serviceHTTPResult {
					r, err := http.NewRequestWithContext(t.Context(), "GET", "https://preview.example.test/", nil)
					if err != nil {
						t.Fatal(err)
					}
					if credential {
						r.AddCookie(&http.Cookie{Name: httpaccess.VisitorTokenCookie, Value: token.Reveal()})
					}
					return serviceHTTPDo(client, r)
				}
				for i := range 2 {
					got := get(true)
					if got.err != nil || got.status != 200 || (i == 1 && got.header.Get("Cache-Status") != "tnl; hit") {
						t.Fatal("authorized request did not reach shared cache", i, got)
					}
				}
				if forwarded.Load() != 1 {
					t.Fatal("cache did not reduce application requests", forwarded.Load())
				}
				if got := get(false); got.err != nil || got.status != 403 || got.header.Get("Cache-Status") != "" {
					t.Fatal("cached content bypassed visitor authorization", got)
				}
				if got := get(true); got.err != nil || got.status != 503 || got.header.Get("Cache-Status") != "" {
					t.Fatal("cache hit bypassed total request budget", got)
				}
				update.View.VisitorPolicyRevision++
				update.View.ObservedAt = time.Now()
				update.View.ValidUntil = update.View.ObservedAt.Add(time.Minute)
				if err := policy.Apply(policy.Begin(), update); err != nil {
					t.Fatal(err)
				}
				if got := get(true); got.err != nil || got.status != 403 || got.header.Get("Cache-Status") != "" || forwarded.Load() != 1 {
					t.Fatal("revoked visitor received cached data", got, forwarded.Load())
				}
			})
		}
	}
}

func TestServiceHTTPCacheApproval(t *testing.T) {
	cfg, control := lifecycleFixture(t)
	approved, err := control.GetPublisherService(t.Context(), cfg.ServiceID, "")
	if err != nil {
		t.Fatal(err)
	}
	approved.Protocol, approved.Endpoint.Port = controlv1.ServiceProtocolHTTP, 443
	approved.HttpCache = &controlv1.ProjectHTTPCache{Enabled: new(true), MaxBytes: new(int64(64 << 20)), MaxEntryBytes: new(int64(2 << 20)), MaxEntries: new(2048)}
	prepared, err := newManagedPrepared(control.prep, approved, cfg)
	if err != nil || !prepared.httpCacheSettings.Enabled || *prepared.httpCacheSettings.MaxBytes != 64<<20 {
		t.Fatal("publisher lost approved cache settings", err)
	}
	approved.HttpCache.MaxEntryBytes = new(int64(128 << 20))
	*approved.HttpCache.MaxBytes = 65 << 20
	if *prepared.httpCacheSettings.MaxBytes != 64<<20 {
		t.Fatal("preparation retained mutable approved cache settings")
	}
	if _, err := newManagedPrepared(control.prep, approved, cfg); err == nil {
		t.Fatal("publisher accepted an entry limit above the run budget")
	}
}
