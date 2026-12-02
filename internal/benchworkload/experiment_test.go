package benchworkload

import (
	"context"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type heldCadenceWriter struct {
	headers http.Header
	writes  atomic.Int64
	flushed chan struct{}
}

func (w *heldCadenceWriter) Header() http.Header { return w.headers }
func (*heldCadenceWriter) WriteHeader(int)       {}
func (w *heldCadenceWriter) Write(p []byte) (int, error) {
	w.writes.Add(1)
	return len(p), nil
}
func (w *heldCadenceWriter) Flush() {
	select {
	case w.flushed <- struct{}{}:
	default:
	}
}

func TestHeldOriginExplicitCadenceAndIdleCancellation(t *testing.T) {
	for _, interval := range []time.Duration{0, time.Second} {
		t.Run(interval.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := &heldCadenceWriter{headers: make(http.Header), flushed: make(chan struct{}, 1)}
				done := make(chan struct{})
				go func() {
					defer close(done)
					OriginWithHeldInterval(8, interval).ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", "/hold", nil))
				}()
				<-w.flushed
				time.Sleep(2*time.Second + time.Millisecond)
				want := int64(1)
				if interval > 0 {
					want = 3
				}
				if got := w.writes.Load(); got != want {
					t.Fatal("held origin emitted the wrong number of ticks", got, want)
				}
				cancel()
				<-done
			})
		})
	}
}

func TestVisitorConnectionReuseIsExplicitAndRunOwned(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(map[bool]string{false: "fresh", true: "reused"}[reuse], func(t *testing.T) {
			var connections atomic.Int64
			server := httptest.NewUnstartedServer(Origin(128))
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					connections.Add(1)
				}
			}
			server.StartTLS()
			defer server.Close()
			roots := x509.NewCertPool()
			roots.AddCert(server.Certificate())
			visitor := Visitor{Roots: roots, PayloadBytes: 128, ReuseConnections: reuse}
			result, err := visitor.Run(t.Context(), VisitorConfig{Rate: 10, Workers: 1, QueueSlots: 8, Duration: 300 * time.Millisecond}, []string{server.URL})
			if err != nil || result.Successes != 3 || result.Failures != 0 {
				t.Fatal("connection-reuse fixture did not complete identical requests", result, err)
			}
			want := int64(3)
			if reuse {
				want = 1
			}
			if got := connections.Load(); got != want {
				t.Fatal("unexpected TCP connection count", got, want)
			}
			if result.NewConnections != int(want) || result.ReusedConnections != 3-int(want) {
				t.Fatal("connection observations disagree with the listener", result.NewConnections, result.ReusedConnections, want)
			}
		})
	}
}
