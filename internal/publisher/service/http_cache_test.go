package service

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/publisher/httpaccess"
	"github.com/madebyentropy/tnl/internal/publisher/toolbar"
)

func TestServiceHTTPPreservesApplicationCaching(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		name := "http1"
		if h2 {
			name = "http2"
		}
		t.Run(name, func(t *testing.T) {
			for _, feedback := range []bool{false, true} {
				name := "without-feedback"
				if feedback {
					name = "with-feedback"
				}
				t.Run(name, func(t *testing.T) {
					for _, anonymous := range []bool{false, true} {
						name := "restricted"
						if anonymous {
							name = "anonymous"
						}
						t.Run(name, func(t *testing.T) {
							cases := []struct {
								path   string
								status int
								cache  []string
							}{
								{"/immutable.js", http.StatusOK, []string{"max-age=31536000,immutable"}},
								{"/revalidate.js", http.StatusOK, []string{"no-cache"}},
								{"/not-modified.js", http.StatusNotModified, []string{"no-cache"}},
								{"/private.json", http.StatusOK, []string{"private, max-age=60"}},
								{"/no-store.json", http.StatusOK, []string{"no-store"}},
								{"/no-policy.json", http.StatusOK, nil},
								{"/multiple.js", http.StatusOK, []string{"public", "max-age=60"}},
								{"/partial.js", http.StatusPartialContent, []string{"public, max-age=60"}},
								{"/redirect", http.StatusTemporaryRedirect, []string{"private, max-age=60"}},
								{"/app-error", http.StatusServiceUnavailable, []string{"no-cache"}},
							}
							client, policy, update, token := serviceHTTPConfiguredFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
								for _, test := range cases {
									if r.URL.Path != test.path {
										continue
									}
									for _, value := range test.cache {
										w.Header().Add("Cache-Control", value)
									}
									w.Header().Set("ETag", `"application-version"`)
									w.Header().Set("Vary", "Accept-Encoding")
									w.Header().Set("Last-Modified", "Wed, 02 Dec 2026 12:00:00 GMT")
									w.Header().Set("Content-Type", "text/javascript")
									if test.status == http.StatusPartialContent {
										w.Header().Set("Content-Range", "bytes 0-2/3")
									}
									if test.status == http.StatusTemporaryRedirect {
										w.Header().Set("Location", "/destination")
									}
									w.WriteHeader(test.status)
									if test.status != http.StatusNotModified {
										_, _ = io.WriteString(w, "app")
									}
									return
								}
								t.Error("unexpected application path", r.URL.Path)
							}), h2, false, func(f *HTTP) {
								if feedback {
									f.ResponseHooks.ModifyHTML = toolbar.Inject
								}
							})
							client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
							if anonymous {
								update.Anonymous = true
								update.View.VisitorPolicyRevision++
								now := time.Now()
								update.View.ObservedAt, update.View.ValidUntil = now, now.Add(10*time.Second)
								if err := policy.Apply(policy.Begin(), update); err != nil {
									t.Fatal(err)
								}
							}
							for _, test := range cases {
								t.Run(test.path, func(t *testing.T) {
									request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://preview.example.test"+test.path, nil)
									if err != nil {
										t.Fatal(err)
									}
									if !anonymous {
										request.Header.Set(httpaccess.VisitorTokenHeader, token.Reveal())
									}
									response, err := client.Do(request)
									if err != nil {
										t.Fatal(err)
									}
									body, err := io.ReadAll(response.Body)
									_ = response.Body.Close()
									if err != nil || response.StatusCode != test.status || !slices.Equal(response.Header.Values("Cache-Control"), test.cache) {
										t.Fatalf("application response changed: status=%d cache=%q body=%q error=%v", response.StatusCode, response.Header.Values("Cache-Control"), body, err)
									}
									if response.Header.Get("ETag") != `"application-version"` ||
										response.Header.Get("Vary") != "Accept-Encoding" ||
										response.Header.Get("Last-Modified") != "Wed, 02 Dec 2026 12:00:00 GMT" {
										t.Fatal("application cache validators changed", response.Header)
									}
									if test.status == http.StatusPartialContent && response.Header.Get("Content-Range") != "bytes 0-2/3" {
										t.Fatal("application range changed", response.Header)
									}
									if test.status == http.StatusTemporaryRedirect && response.Header.Get("Location") != "/destination" {
										t.Fatal("application redirect changed", response.Header)
									}
								})
							}
						})
					}
				})
			}
		})
	}
}

func TestServiceHTTPFeedbackPreservesCompressedAssets(t *testing.T) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := io.WriteString(writer, "application asset"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	for _, h2 := range []bool{false, true} {
		name := "http1"
		if h2 {
			name = "http2"
		}
		t.Run(name, func(t *testing.T) {
			client, _, _, token := serviceHTTPConfiguredFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Accept-Encoding") != "gzip, br, zstd" {
					t.Error("feedback changed asset compression negotiation", r.Header.Get("Accept-Encoding"))
				}
				w.Header().Set("Content-Type", "text/javascript")
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Cache-Control", "max-age=31536000,immutable")
				w.Header().Set("ETag", `"compressed-asset"`)
				_, _ = w.Write(compressed.Bytes())
			}), h2, false, func(f *HTTP) {
				f.ResponseHooks.ModifyHTML = toolbar.Inject
			})
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://preview.example.test/asset.js", nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set(httpaccess.VisitorTokenHeader, token.Reveal())
			request.Header.Set("Accept", "*/*")
			request.Header.Set("Accept-Encoding", "gzip, br, zstd")
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if err != nil || !bytes.Equal(body, compressed.Bytes()) || response.Header.Get("Content-Encoding") != "gzip" ||
				response.Header.Get("Cache-Control") != "max-age=31536000,immutable" || response.Header.Get("ETag") != `"compressed-asset"` {
				t.Fatalf("compressed application asset changed: headers=%v bytes=%d error=%v", response.Header, len(body), err)
			}
		})
	}
}

func TestServiceHTTPFeedbackKeepsModifiedHTMLNoncacheable(t *testing.T) {
	client, _, _, token := serviceHTTPConfiguredFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "" {
			t.Error("HTML modification did not request an uncompressed page")
		}
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("ETag", `"original-page"`)
		_, _ = io.WriteString(w, "<html><head></head><body>app</body></html>")
	}), true, false, func(f *HTTP) {
		f.ResponseHooks.ModifyHTML = toolbar.Inject
	})
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://preview.example.test/", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set(httpaccess.VisitorTokenHeader, token.Reveal())
	request.Header.Set("Accept", "text/html")
	request.Header.Set("Accept-Encoding", "gzip, br, zstd")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	_, script := toolbar.Script()
	if err != nil || !strings.Contains(string(body), script) || response.Header.Get("ETag") != "" ||
		!slices.Equal(response.Header.Values("Cache-Control"), []string{"no-store"}) {
		t.Fatalf("modified HTML caching changed: headers=%v body=%q error=%v", response.Header, body, err)
	}
}
