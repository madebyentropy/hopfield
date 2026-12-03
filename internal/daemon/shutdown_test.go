package daemon

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	clientcontrol "github.com/madebyentropy/tnl/internal/client/control"
	controlpublic "github.com/madebyentropy/tnl/internal/control/api/public"
	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

func TestControlHTTPShutdownUsesDrainBudget(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(map[bool]string{false: "public", true: "private"}[private], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started, release := make(chan struct{}), make(chan struct{})
				d, client := newControlShutdownFixture(t, private, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					close(started)
					select {
					case <-release:
						if dctx := r.Context().Err(); dctx != nil {
							t.Error("admitted request was canceled before its drain deadline", dctx)
						}
						_, _ = io.WriteString(w, "completed")
					case <-r.Context().Done():
						t.Error("admitted request canceled during drain")
					}
				}))
				requestDone := make(chan error, 1)
				go func() {
					response, err := client.Get("http://control.test/hold")
					if err == nil {
						body, readErr := io.ReadAll(response.Body)
						err = errors.Join(readErr, response.Body.Close())
						if response.StatusCode != http.StatusOK || string(body) != "completed" {
							t.Errorf("drained response = %s, %q", response.Status, body)
						}
					}
					requestDone <- err
				}()
				<-started
				shutdownDone := make(chan error, 1)
				go func() { shutdownDone <- d.shutdown(10 * time.Second) }()
				synctest.Wait()
				if !d.draining.Load() {
					t.Fatal("control stayed ready during shutdown")
				}
				time.Sleep(7 * time.Second)
				synctest.Wait()
				if d.ctx.Err() != nil {
					t.Fatal("component lifetime ended before the configured HTTP drain")
				}
				close(release)
				if err := <-requestDone; err != nil {
					t.Fatal(err)
				}
				if err := <-shutdownDone; err != nil {
					t.Fatal(err)
				}
				if d.ctx.Err() == nil {
					t.Fatal("component lifetime survived shutdown")
				}
			})
		})
	}
}

func TestControlHTTPShutdownCancelsRequestsAtDrainDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, canceled := make(chan struct{}), make(chan struct{})
		d, client := newControlShutdownFixture(t, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			close(canceled)
		}))
		requestDone := make(chan error, 1)
		go func() {
			response, err := client.Get("http://control.test/hold")
			if response != nil {
				_ = response.Body.Close()
			}
			requestDone <- err
		}()
		<-started
		shutdownDone := make(chan error, 1)
		go func() { shutdownDone <- d.shutdown(time.Second) }()
		synctest.Wait()
		if d.ctx.Err() != nil {
			t.Fatal("workers stopped before the HTTP drain deadline")
		}
		if err := <-shutdownDone; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown deadline = %v", err)
		}
		<-canceled
		if err := <-requestDone; err == nil {
			t.Fatal("expired request completed successfully")
		}
	})
}

func TestControlHTTPShutdownWatchReconnectsToAnotherReplica(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &shutdownWatchStore{compared: make(chan struct{}, 1)}
		startReplica := func() (*daemon, *clientcontrol.Client) {
			mux := http.NewServeMux()
			d, httpClient := newControlShutdownFixture(t, false, mux)
			watch := controlpublic.NewPublisherWatch(store)
			watchLifetime, stopWatch := context.WithCancel(d.ctx)
			d.stopPublisherWatch = stopWatch
			d.start("run publisher watch", func() error { return watch.Run(watchLifetime) })
			handler, err := controlpublic.NewHandler(controlpublic.Config{
				PublisherWatch: watch, AcceptingNewWork: func() bool { return !d.draining.Load() },
			}, controlpublic.Stores{}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			mux.Handle("/", handler)
			client, err := clientcontrol.New("http://127.0.0.1:8080", httpClient, "")
			if err != nil {
				t.Fatal(err)
			}
			return d, client
		}
		d, client := startReplica()
		runs := []controlv1.PublisherWatchRun{{
			ServiceId: "svc_0000000000000000000000", ServiceRunId: "srun_0000000000000000000000",
			RunNumber: 1, RunToken: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", ConnectorRevision: new(int64(0)),
			PolicyBookmark: new(strings.Repeat("0", 64)),
		}}
		requestDone := make(chan error, 1)
		go func() {
			_, err := client.WatchPublisherRuns(t.Context(), runs)
			requestDone <- err
		}()
		<-store.compared
		shutdownDone := make(chan error, 1)
		start := time.Now()
		go func() { shutdownDone <- d.shutdown(30 * time.Second) }()
		if err := <-requestDone; !errors.Is(err, clientcontrol.ErrUnavailable) {
			t.Fatalf("watch did not receive a retryable response: %v", err)
		}
		if err := <-shutdownDone; err != nil {
			t.Fatal(err)
		}
		if time.Since(start) >= time.Second {
			t.Fatal("watch consumed the HTTP drain budget")
		}
		store.revision.Store(1)
		other, reconnected := startReplica()
		changes, err := reconnected.WatchPublisherRuns(t.Context(), runs)
		if err != nil || len(changes) != 1 || changes[0].ConnectorRevision != 1 ||
			changes[0].ServiceRunId != runs[0].ServiceRunId {
			t.Fatal("reconnected watch lost its original bookmark", changes, err)
		}
		if err := other.shutdown(time.Second); err != nil {
			t.Fatal(err)
		}
	})
}

type shutdownWatchStore struct {
	revision atomic.Int64
	compared chan struct{}
}

func (*shutdownWatchStore) AuthorizeConnectorPeerWatches(_ context.Context, runs []controlv1.PublisherWatchRun) ([]error, error) {
	return make([]error, len(runs)), nil
}

func (s *shutdownWatchStore) CompareConnectorPeerWatchVersions(_ context.Context, seen []controlstate.ConnectorPeerWatchVersion) ([]controlstate.ConnectorPeerWatchVersion, error) {
	var changes []controlstate.ConnectorPeerWatchVersion
	for _, scope := range seen {
		if current := s.revision.Load(); current != scope.Revision {
			changes = append(changes, controlstate.ConnectorPeerWatchVersion{
				RunID: scope.RunID, Revision: current, PolicyBookmark: strings.Repeat("0", 64),
			})
		}
	}
	select {
	case s.compared <- struct{}{}:
	default:
	}
	return changes, nil
}

// in-memory sockets let synctest cross the old six-second limit without sleeps
// on wall-clock time, while exercising net/http request and connection shutdown.
func newControlShutdownFixture(t *testing.T, private bool, handler http.Handler) (*daemon, *http.Client) {
	t.Helper()
	lifetime, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	d := &daemon{ctx: lifetime, cancel: cancel, componentDone: make(chan error, 1)}
	listener := newConnectionListener(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080})
	server := controlHTTPServer(handler, nil)
	if private {
		d.privateControlServer, d.privateControlListener = server, listener
	} else {
		d.controlServer, d.controlListener = server, listener
	}
	d.start("serve control fixture", func() error {
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	})
	d.start("join control worker", func() error {
		<-lifetime.Done()
		return nil
	})
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		server, client := net.Pipe()
		if !listener.Enqueue(server) {
			_ = server.Close()
			_ = client.Close()
			return nil, net.ErrClosed
		}
		return client, nil
	}}
	t.Cleanup(transport.CloseIdleConnections)
	t.Cleanup(func() { _ = server.Close() })
	return d, &http.Client{Transport: transport}
}
