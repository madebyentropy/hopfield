package proxy

import (
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/madebyentropy/tnl/internal/policy/applicationlimits"
	"github.com/madebyentropy/tnl/internal/publisher/httpcache"
	"github.com/madebyentropy/tnl/internal/transport/httpstream"
)

func TestCacheReplaysOriginalResponseThroughEveryHook(t *testing.T) {
	var forwarded atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("ETag", `"app"`)
		_, _ = io.WriteString(w, "<p>app</p>")
	}))
	defer upstream.Close()
	budget, err := httpcache.NewBudget(httpcache.DefaultProcessBytes)
	if err != nil {
		t.Fatal(err)
	}
	cache, err := httpcache.New(applicationlimits.HTTPCache{Enabled: true}, budget)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	var observed, modified int
	handler, err := New(Config{Target: upstream.URL, Hostname: "app.example", Cache: cache, Hooks: httpstream.ResponseHooks{
		Observe: func(response *http.Response) error {
			observed++
			if response.Header.Get("ETag") != `"app"` || response.Request.Header.Get("X-Request") != fmt.Sprint(observed) {
				t.Error("cache captured modified headers or retained another request", response.Header, response.Request.Header)
			}
			return nil
		},
		ModifyHTML: func(response *http.Response) error {
			modified++
			body, err := io.ReadAll(response.Body)
			closeErr := response.Body.Close()
			if err != nil || closeErr != nil || string(body) != "<p>app</p>" {
				t.Error("cache captured an injected body", string(body), err, closeErr)
			}
			response.Body = io.NopCloser(strings.NewReader(fmt.Sprintf("%s:%d", body, modified)))
			response.ContentLength = -1
			response.Header.Del("Content-Length")
			response.Header.Del("ETag")
			response.Header.Set("Set-Cookie", fmt.Sprintf("request=%d", modified))
			response.Header.Set("Cache-Control", "no-store")
			return nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	for i := range 3 {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = "app.example"
		r.TLS = &tls.ConnectionState{ServerName: r.Host}
		r.Header.Set("X-Request", fmt.Sprint(i+1))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Body.String() != fmt.Sprintf("<p>app</p>:%d", i+1) || w.Header().Get("Set-Cookie") != fmt.Sprintf("request=%d", i+1) ||
			w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cache replayed another visitor's modified response", w.Body.String(), w.Header())
		}
	}
	if forwarded.Load() != 1 || observed != 3 || modified != 3 {
		t.Fatal("cache missed origin or skipped hooks", forwarded.Load(), observed, modified)
	}
}

func TestCacheIsolatesMountedAndReplacementTargets(t *testing.T) {
	var forwarded atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
		w.Header().Set("Cache-Control", "max-age=60")
		_, _ = io.WriteString(w, fmt.Sprint(forwarded.Load()))
	}))
	defer upstream.Close()
	budget, _ := httpcache.NewBudget(httpcache.DefaultProcessBytes)
	cache, err := httpcache.New(applicationlimits.HTTPCache{Enabled: true}, budget)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	identity := "app-one"
	handler, err := New(Config{Target: upstream.URL, Hostname: "app.example", Cache: cache,
		ResolveTarget: func(*http.Request) (string, string, error) { return upstream.URL, identity, nil },
		Mounts:        []Mount{{Prefix: "/api", Target: upstream.URL, StripPrefix: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	for _, tc := range []struct{ path, want string }{{"/", "1"}, {"/", "1"}, {"/api/", "2"}, {"/api/", "2"}} {
		r := httptest.NewRequest("GET", tc.path, nil)
		r.Host = "app.example"
		r.TLS = &tls.ConnectionState{ServerName: r.Host}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Body.String() != tc.want {
			t.Fatal("base and mounted target caches collided", tc.path, w.Body.String())
		}
	}
	identity = "app-two"
	r := httptest.NewRequest("GET", "/", nil)
	r.Host = "app.example"
	r.TLS = &tls.ConnectionState{ServerName: r.Host}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Body.String() != "3" {
		t.Fatal("target replacement retained an old response", w.Body.String())
	}
}
