package service

import (
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
	"github.com/madebyentropy/tnl/internal/observability"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
	"github.com/madebyentropy/tnl/pkg/protocol/tunnelv1"
)

func TestNetworkPathFollowsEachHTTPConnectionAndReplacement(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "http1", true: "http2"}[h2], func(t *testing.T) {
			paths := make(chan observability.NetworkPath, 16)
			f := newPendingHTTPFixture(t, 4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path, ok := observability.NetworkPathFromContext(r.Context())
				if !ok {
					t.Error("accepted request lost its network path")
				}
				paths <- path
				_, _ = io.WriteString(w, "unchanged application response")
			}))
			open := func(slot uint8, region string) *compositionHTTPClient {
				return newCompositionHTTPClient(t, f, slot, h2, func(h *tunnelv1.ServiceForwardingHeader) {
					h.NetworkPath = &tunnelv1.ServiceNetworkPath{Version: 1, IngressRegion: "aws:us-east-1", RelayRegion: region}
				})
			}
			first, second := open(0, "aws:us-west-1"), open(1, "aws:us-east-1")
			request := func(c *compositionHTTPClient) observability.NetworkPath {
				t.Helper()
				r, _ := http.NewRequestWithContext(f.ctx, http.MethodGet, "https://"+f.source.prepared.managedHostname+"/", nil)
				r.Header.Set("Authorization", "Bearer unchanged-application")
				r.Header.Set("Tnl-Network-Path", `{"relay_region":"forged"}`)
				r.Header.Set("Traceparent", "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01")
				response, err := c.roundTrip(r)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if err != nil || string(body) != "unchanged application response" {
					t.Fatal(string(body), err)
				}
				path := claimedAwait(t, paths)
				h := c.visitor.header
				if path.IngressRegion != "aws:us-east-1" || path.RelayRegion != h.NetworkPath.RelayRegion ||
					path.ConnectionSlot != h.ConnectionSlot || path.PublisherConnectionID != h.PublisherConnectionID ||
					path.VisitorConnectionID != h.VisitorConnectionID || path.PublisherTransport != "wss" ||
					path.IngressID != h.PublicService.IngressID || path.RelayID != h.RelayID ||
					path.ConnectionAssignmentRevision != h.ConnectionAssignmentRevision || path.TraceParent == r.Header.Get("Traceparent") {
					t.Error("request path was inferred, forged, or shared across connections", path, h)
				}
				return path
			}
			firstPath := request(first)
			secondPath := request(second)
			if firstPath.VisitorConnectionID == secondPath.VisitorConnectionID || request(first) != firstPath {
				t.Fatal("keep-alive requests did not retain their own connection path")
			}
			if h2 {
				var workers sync.WaitGroup
				for range 4 {
					workers.Go(func() { request(first) })
				}
				workers.Wait()
			}
			first.visitor.close()
			first.visitor.join(t)
			next := f.source.bound.connections
			next[0].PublisherConnectionId, _ = opaqueid.New(opaqueid.PublisherConnectionPrefix)
			next[0].ConnectionAssignmentRevision++
			if err := f.source.bound.ApplyHeartbeat(controlv1.ServiceRunState{
				ServiceId: f.source.prepared.Preparation.ServiceId, ServiceRunId: f.source.prepared.Preparation.ServiceRunId,
				RunNumber: f.source.prepared.Preparation.RunNumber, State: "ready", PublisherExpiresAt: time.Now().Add(time.Minute),
				PublisherConnections: []controlv1.ConnectionAssignment{next[0], next[1]},
			}); err != nil {
				t.Fatal(err)
			}
			f.current[0] = f.connect(t, 0)
			replacement := request(open(0, "aws:us-east-1"))
			if replacement.PublisherConnectionID == firstPath.PublisherConnectionID ||
				replacement.ConnectionAssignmentRevision <= firstPath.ConnectionAssignmentRevision {
				t.Fatal("reconnection reused stale path metadata")
			}
		})
	}
}
