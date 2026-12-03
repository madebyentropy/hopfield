package httpcache

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/policy/applicationlimits"
	"github.com/madebyentropy/tnl/internal/transport/httpstream"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testCache(t *testing.T, settings applicationlimits.HTTPCache, budget *Budget) *Cache {
	t.Helper()
	settings.Enabled = true
	if budget == nil {
		var err error
		budget, err = NewBudget(DefaultProcessBytes)
		if err != nil {
			t.Fatal(err)
		}
	}
	c, err := New(settings, budget)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func testResponse(r *http.Request, body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Cache-Control": {"public, max-age=60"}},
		Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r}
}

func request(c *Cache, path string) *http.Request {
	return c.Select(httptest.NewRequest("GET", "https://app.test"+path, nil), "base", "target-one")
}

func consume(t *testing.T, response *http.Response, err error) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if readErr != nil || closeErr != nil {
		t.Fatal(readErr, closeErr)
	}
	return string(body)
}

func TestFreshnessAndRequestDirectives(t *testing.T) {
	for _, headers := range []http.Header{
		{"Cache-Control": {"public, max-age=60"}},
		{"Cache-Control": {"max-age=1, s-maxage=60"}},
		{"Date": {"Thu, 01 Jan 2026 00:00:00 GMT"}, "Expires": {"Thu, 01 Jan 2026 00:01:00 GMT"}},
	} {
		t.Run(fmt.Sprint(headers), func(t *testing.T) {
			c := testCache(t, applicationlimits.HTTPCache{}, nil)
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			c.now = func() time.Time { return now }
			calls := 0
			transport := c.Transport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				response := testResponse(r, "origin")
				response.Header = headers.Clone()
				response.Header.Set("Age", "10")
				return response, nil
			}))
			for i := range 2 {
				response, err := transport.RoundTrip(request(c, "/"))
				if body := consume(t, response, err); body != "origin" {
					t.Fatal(body)
				}
				if i == 1 && (calls != 1 || response.Header.Get("Age") != "11" || response.Header.Get("Cache-Status") != "tnl; hit") {
					t.Fatal("missed fresh entry or lost upstream age", calls, response.Header)
				}
				now = now.Add(time.Second)
			}
			for _, directive := range []string{"max-age=0", "no-cache", "no-store", "min-fresh=60", "max-age=invalid"} {
				r := request(c, "/")
				r.Header.Set("Cache-Control", directive)
				before := calls
				response, err := transport.RoundTrip(r)
				consume(t, response, err)
				if calls != before+1 {
					t.Fatal("request directive reused cache", directive)
				}
			}
			now = now.Add(61 * time.Second)
			before := calls
			response, err := transport.RoundTrip(request(c, "/"))
			consume(t, response, err)
			if calls != before+1 {
				t.Fatal("served stale entry")
			}
			r := request(c, "/missing")
			r.Header.Set("Cache-Control", "only-if-cached")
			response, err = transport.RoundTrip(r)
			consume(t, response, err)
			if response.StatusCode != 504 || calls != before+1 {
				t.Fatal("only-if-cached contacted the origin", calls, response.StatusCode)
			}
		})
	}
}

func TestProcessCacheBudgetSettings(t *testing.T) {
	for _, value := range []string{"", "0", "-1", "NaN", "9007199254740992"} {
		_, err := resolveProcessBudget(func(string) (string, bool) { return value, true })
		if err == nil {
			t.Fatal("invalid process limit accepted", value)
		}
	}
	defaults, err := resolveProcessBudget(func(string) (string, bool) { return "", false })
	if err != nil || defaults.max != 128<<20 {
		t.Fatal("process cache default changed", defaults, err)
	}
	custom, err := resolveProcessBudget(func(string) (string, bool) { return "1024", true })
	if err != nil || custom.max != 1024 {
		t.Fatal("process cap was not captured", custom, err)
	}
}

func TestRequestRefreshCanRetireOldPublicData(t *testing.T) {
	c := testCache(t, applicationlimits.HTTPCache{}, nil)
	calls := 0
	transport := c.Transport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		response := testResponse(r, fmt.Sprint(calls))
		if calls == 2 {
			response.Header.Set("Cache-Control", "private, no-store")
		}
		return response, nil
	}))
	response, err := transport.RoundTrip(request(c, "/"))
	consume(t, response, err)
	refresh := request(c, "/")
	refresh.Header.Set("Cache-Control", "no-cache")
	response, err = transport.RoundTrip(refresh)
	consume(t, response, err)
	response, err = transport.RoundTrip(request(c, "/"))
	if body := consume(t, response, err); body != "3" {
		t.Fatal("refresh left old public data reusable", body)
	}
}

func TestCacheBodiesAllowConcurrentReadAndClose(t *testing.T) {
	c := testCache(t, applicationlimits.HTTPCache{}, nil)
	transport := c.Transport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return testResponse(r, strings.Repeat("a", 10<<10)), nil
	}))
	response, err := transport.RoundTrip(request(c, "/"))
	consume(t, response, err)
	for range 100 {
		response, err := transport.RoundTrip(request(c, "/"))
		if err != nil {
			t.Fatal(err)
		}
		var work sync.WaitGroup
		work.Go(func() { _, _ = io.Copy(io.Discard, response.Body) })
		work.Go(func() { _ = response.Body.Close() })
		work.Wait()
	}
}

func TestResponseCacheEligibility(t *testing.T) {
	for _, header := range []http.Header{
		{},
		{"Cache-Control": {"private, max-age=60"}},
		{"Cache-Control": {"no-store, max-age=60"}},
		{"Cache-Control": {`no-cache="Set-Cookie", max-age=60`}},
		{"Cache-Control": {"max-age=60, max-age=60"}},
		{"Cache-Control": {"max-age=-1"}},
		{"Cache-Control": {"max-age=999999999999999"}},
		{"Cache-Control": {"max-age=60"}, "Set-Cookie": {"session=secret"}},
		{"Cache-Control": {"max-age=60"}, "Vary": {"*"}},
		{"Cache-Control": {"max-age=60"}, "Age": {"60"}},
		{"Cache-Control": {"max-age=60"}, "Age": {"bogus"}},
		{"Cache-Control": {"max-age=60"}, "Date": {"bogus"}},
		{"Cache-Control": {"max-age=60"}, "Content-Type": {"text/event-stream"}},
		{"Cache-Control": {"max-age=60"}, "Content-Range": {"bytes 0-1/2"}},
		{"Cache-Control": {"max-age=60"}, "Trailer": {"Digest"}},
	} {
		t.Run(fmt.Sprint(header), func(t *testing.T) {
			c := testCache(t, applicationlimits.HTTPCache{}, nil)
			calls := 0
			transport := c.Transport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				response := testResponse(r, "not cached")
				response.Header = header.Clone()
				return response, nil
			}))
			for range 2 {
				response, err := transport.RoundTrip(request(c, "/"))
				consume(t, response, err)
			}
			if calls != 2 || c.used != 0 {
				t.Fatal("cached ineligible response", calls, c.used)
			}
		})
	}
}

func TestCredentialsRangesReadinessAndConditionalsBypass(t *testing.T) {
	for _, header := range []string{"Cookie", "Authorization", "Proxy-Authorization", "Range", "Upgrade", "If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since", "If-Range", "Pragma"} {
		t.Run(header, func(t *testing.T) {
			c := testCache(t, applicationlimits.HTTPCache{}, nil)
			calls := 0
			transport := c.Transport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				return testResponse(r, "origin"), nil
			}))
			response, err := transport.RoundTrip(request(c, "/"))
			consume(t, response, err)
			for range 2 {
				r := request(c, "/")
				r.Header.Set(header, "no-cache")
				response, err := transport.RoundTrip(r)
				consume(t, response, err)
			}
			for _, r := range []*http.Request{
				httpstream.WithReadinessProbe(request(c, "/")),
				request(c, "/__tnl/status"),
			} {
				response, err := transport.RoundTrip(r)
				consume(t, response, err)
			}
			certificateRequest := request(c, "/")
			certificateRequest.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{}}}
			response, err = transport.RoundTrip(certificateRequest)
			consume(t, response, err)
			if calls != 6 {
				t.Fatal("bypass reached a cached body", calls)
			}
		})
	}
}

func TestVariantsRawURLsHostsAndResponseIsolation(t *testing.T) {
	c := testCache(t, applicationlimits.HTTPCache{}, nil)
	calls := 0
	transport := c.Transport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		response := testResponse(r, fmt.Sprint(calls))
		response.Header.Set("Vary", "Accept-Encoding, Accept-Language")
		response.Header.Set("Content-Encoding", "gzip")
		return response, nil
	}))
	for _, path := range []string{"/a%2Fb?b=2&a=1", "/a/b?b=2&a=1", "/a%2Fb?a=1&b=2"} {
		for _, host := range []string{"app.test", "alias.test"} {
			for _, encoding := range []string{"gzip", "br", ""} {
				for _, language := range []string{"en", "fr"} {
					before := calls
					for i := range 2 {
						r := request(c, path)
						r.Host = host
						r.Header.Set("Accept-Encoding", encoding)
						r.Header.Set("Accept-Language", language)
						response, err := transport.RoundTrip(r)
						consume(t, response, err)
						if calls != before+1 || response.Header.Get("Content-Encoding") != "gzip" {
							t.Fatal("variant collision or changed representation", i, calls, response.Header)
						}
						response.Header.Set("Set-Cookie", "must-not-be-cached")
					}
				}
			}
		}
	}
}

func TestWritesAndTargetReplacementFenceInflightFills(t *testing.T) {
	c := testCache(t, applicationlimits.HTTPCache{}, nil)
	calls := 0
	transport := c.Transport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return testResponse(r, fmt.Sprint(calls)), nil
	}))
	stale, err := transport.RoundTrip(request(c, "/slow"))
	if err != nil {
		t.Fatal(err)
	}
	post := request(c, "/write")
	post.Method = "POST"
	response, err := transport.RoundTrip(post)
	consume(t, response, err)
	consume(t, stale, nil)
	response, err = transport.RoundTrip(request(c, "/slow"))
	if body := consume(t, response, err); body != "3" {
		t.Fatal("late pre-write fill was published", body)
	}
	staleRequest := request(c, "/late")
	replaced := c.Select(httptest.NewRequest("GET", "https://app.test/slow", nil), "base", "target-two")
	response, err = transport.RoundTrip(replaced)
	if body := consume(t, response, err); body != "4" {
		t.Fatal("replacement used retired target data", body)
	}
	response, err = transport.RoundTrip(staleRequest)
	consume(t, response, err)
	if c.targets["base"].identity != "target-two" {
		t.Fatal("late request resurrected a retired target")
	}
	response, err = transport.RoundTrip(replaced)
	if body := consume(t, response, err); body != "4" {
		t.Fatal("late retired request replaced current target", body)
	}
}

func TestByteEntryAndProcessBudgetsIncludeFillsAndPinnedHits(t *testing.T) {
	budget, err := NewBudget(22 << 10)
	if err != nil {
		t.Fatal(err)
	}
	settings := applicationlimits.HTTPCache{MaxBytes: new(int64(20 << 10)), MaxEntryBytes: new(int64(19 << 10)), MaxEntries: new(1)}
	first := testCache(t, settings, budget)
	second := testCache(t, settings, budget)
	next := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return testResponse(r, strings.Repeat("a", 10<<10)), nil
	})
	one, two := first.Transport(next), second.Transport(next)
	response, err := one.RoundTrip(request(first, "/"))
	consume(t, response, err)
	hit, err := one.RoundTrip(request(first, "/"))
	if err != nil || hit.Header.Get("Cache-Status") != "tnl; hit" {
		t.Fatal(err, hit)
	}
	// removing the entry cannot free bytes still pinned by the returned body.
	first.Close()
	retained := budget.used
	response, err = two.RoundTrip(request(second, "/"))
	consume(t, response, err)
	if budget.used != retained || second.lru.Len() != 0 || budget.used > budget.max {
		t.Fatal("process budget omitted live hits or fills", retained, budget.used)
	}
	consume(t, hit, nil)
	if budget.used != 0 {
		t.Fatal("closed hit retained its cache charge", budget.used)
	}
	for _, path := range []string{"/one", "/two"} {
		response, err = two.RoundTrip(request(second, path))
		consume(t, response, err)
	}
	if second.lru.Len() != 1 || second.used > second.max || budget.used > budget.max {
		t.Fatal("entry or run byte budget exceeded", second.lru.Len(), second.used, budget.used)
	}
	second.Close()
	if budget.used != 0 {
		t.Fatal("run shutdown retained cache bytes", budget.used)
	}
}

type failingBody struct{ delivered bool }

func (b *failingBody) Read(p []byte) (int, error) {
	if !b.delivered {
		b.delivered = true
		return copy(p, "partial"), nil
	}
	return 0, io.ErrUnexpectedEOF
}
func (*failingBody) Close() error { return nil }

func TestIncompleteOversizedAndCanceledBodiesDoNotPublish(t *testing.T) {
	for _, kind := range []string{"short", "error", "oversized", "canceled", "early-close"} {
		t.Run(kind, func(t *testing.T) {
			c := testCache(t, applicationlimits.HTTPCache{MaxBytes: new(int64(2048)), MaxEntryBytes: new(int64(1024))}, nil)
			next := c.Transport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				response := testResponse(r, "partial")
				switch kind {
				case "short":
					response.ContentLength++
				case "error":
					response.Body = &failingBody{}
				case "oversized":
					response.Body = io.NopCloser(strings.NewReader(strings.Repeat("x", 2048)))
					response.ContentLength = -1
				}
				return response, nil
			}))
			r := request(c, "/")
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			response, err := next.RoundTrip(r.WithContext(ctx))
			if err != nil {
				t.Fatal(err)
			}
			if kind == "canceled" {
				cancel()
			}
			if kind != "early-close" {
				_, _ = io.Copy(io.Discard, response.Body)
			}
			_ = response.Body.Close()
			if c.lru.Len() != 0 || c.used != 0 {
				t.Fatal("incomplete fill was published or leaked", c.lru.Len(), c.used)
			}
		})
	}
}

func TestConcurrentCacheShutdownAndEviction(t *testing.T) {
	c := testCache(t, applicationlimits.HTTPCache{MaxEntries: new(3)}, nil)
	var calls atomic.Int64
	transport := c.Transport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return testResponse(r, "body"), nil
	}))
	var workers sync.WaitGroup
	for i := range 20 {
		workers.Go(func() {
			for j := range 40 {
				r := request(c, fmt.Sprintf("/%d", (i+j)%5))
				response, err := transport.RoundTrip(r)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
			}
		})
	}
	workers.Go(c.Close)
	workers.Wait()
	if c.used != 0 || c.budget.used != 0 || calls.Load() == 0 {
		t.Fatal("shutdown leaked storage", c.used, c.budget.used)
	}
}

func TestInlineHandlerUsesSameCacheAndPreservesStreamingAndPanic(t *testing.T) {
	for _, mode := range []string{"normal", "flush", "panic"} {
		t.Run(mode, func(t *testing.T) {
			c := testCache(t, applicationlimits.HTTPCache{}, nil)
			calls := 0
			handler := c.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Cache-Control", "public, max-age=60")
				_, _ = io.WriteString(w, "app")
				switch mode {
				case "flush":
					w.(http.Flusher).Flush()
				case "panic":
					panic(http.ErrAbortHandler)
				}
			}))
			for i := range 2 {
				response := httptest.NewRecorder()
				func() {
					defer func() {
						if err, _ := recover().(error); err != nil && !errors.Is(err, http.ErrAbortHandler) {
							t.Error(err)
						}
					}()
					handler.ServeHTTP(response, httptest.NewRequest("GET", "https://app.test/", nil))
				}()
				if response.Body.String() != "app" {
					t.Fatal("changed streaming body", response.Body.String())
				}
				if mode == "normal" && i == 1 && calls != 1 {
					t.Fatal("inline cache not shared across requests")
				}
			}
			if mode != "normal" && (calls != 2 || c.used != 0) {
				t.Fatal("flushed or panicked response was cached", calls, c.used)
			}
		})
	}
}
