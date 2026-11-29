package stream

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/transport/muxsession"
	"github.com/madebyentropy/tnl/internal/transport/peer"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
	"github.com/madebyentropy/tnl/pkg/protocol/tunnelv1"
)

// enter the real coordinator with validated owner facts, without real sockets or
// unrelated fixture workers. fake-clock tests can then spend one specific budget.
func newConnectorDeadlineOwner(t *testing.T) *connectorConnection {
	t.Helper()
	signer, run, pair, request, _ := rebindFixture(t)
	pair.BindingState = controlv1.ConnectorPeerPairBindingActive
	pair.PublisherPreparedUntil = new(pair.ExpiresAt)
	run.ValidUntil = pair.ExpiresAt
	run.Endpoint = &controlv1.ServiceEndpoint{Hostname: "db.example", Port: 25443}
	run.PairReady = &controlv1.ConnectorPeerPairReady{PublisherIdentityId: pair.PublisherIdentityId, Relays: pair.Relays}
	ctx, cancel := context.WithCancelCause(t.Context())
	binding, stopBinding := context.WithCancel(ctx)
	t.Cleanup(func() { cancel(context.Canceled); stopBinding() })
	p := &connectorConnection{
		ctx: ctx, cancel: cancel, packetCtx: ctx, bindingCtx: binding, bindingCancel: stopBinding,
		signer: signer, run: run, pair: pair, owner: request.IdempotencyKey, source: "192.0.2.1",
		until: pair.ExpiresAt, preparedUntil: pair.ExpiresAt, reportedUntil: pair.ExpiresAt,
		highWater: pair.DeliveryGeneration, changed: make(chan struct{}), recover: make(chan struct{}, 1),
		permission: controlv1.VisitorTokenResponse{
			Resource: controlv1.VisitorResourceScope{Kind: controlv1.VisitorResourceScopeKindService, Id: run.ServiceID},
			Hostname: run.Endpoint.Hostname, VisitorToken: "deadline-fixture-permission", ExpiresAt: pair.ExpiresAt,
			ServiceTrustRevision: new(run.TrustRevision),
		},
	}
	p.cleanup = newConnectorCleanup(t.Context(), func() context.Context { return p.ctx })
	p.config = Config{ServiceID: run.ServiceID, Protocol: run.Protocol, TrustRevision: run.TrustRevision, Endpoint: run.Endpoint, MaxConnections: 1}
	var err error
	p.openings, err = prepareConnectorOpenings(ctx, signer, run, pair, p.permission, p.source, p.config.MaxConnections)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

type deadlineWatchSession struct {
	muxsession.Session
	done chan struct{}
}

func (s deadlineWatchSession) Done() <-chan struct{} { return s.done }

func testConnectorReconnectDeadline(t *testing.T) {
	t.Helper()
	for _, fence := range []string{"owner", "installation"} {
		t.Run(fence, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newConnectorDeadlineOwner(t)
				session := newLegRetrySession(t, p.ctx, p.pair, 0, legRetryScript{response: tunnelv1.HelloAccepted})
				var calls [2]atomic.Int32
				key, err := connectorPairSecret(p.pair.Key)
				if err != nil {
					t.Fatal(err)
				}
				previous, err := dialConnectorLeg(p.ctx, p.ctx, legRetryConfig("quic", session, errors.New("unused alternate"), &calls),
					p.signer, p.pair, key, 0, nil, tunnelv1.ConnectorHandoffID{1})
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := previous.Close(); err != nil {
						t.Error("close original deadline-test leg", err)
					}
				}()
				assertLegRetryHello(t, p.ctx, session)
				p.key = key
				p.paths[0] = connectorPath{leg: previous, carrier: peer.NewCarrierSlot()}
				defer func() {
					if err := p.paths[0].carrier.Close(); err != nil {
						t.Error("close deadline-test carrier slot", err)
					}
				}()
				p.session = deadlineWatchSession{done: make(chan struct{})}
				deadline := time.Now().Add(400 * time.Millisecond)
				if fence == "owner" {
					p.until = deadline
				} else {
					p.preparedUntil = deadline
				}
				originalUntil, originalPrepared := p.until, p.preparedUntil
				entered := make(chan time.Time, 2)
				gate := muxsession.ConnectorFunc(func(ctx context.Context, _ muxsession.Endpoint) (muxsession.Session, error) {
					until, _ := ctx.Deadline()
					entered <- until
					<-ctx.Done()
					return nil, context.Cause(ctx)
				})
				p.config.RelayQUIC, p.config.RelayWebSocket = gate, gate
				watched, joined := make(chan struct{}), make(chan struct{})
				done := make(chan struct {
					disposition reconnectDisposition
					err         error
				}, 1)
				go func() { defer close(watched); p.watch() }()
				go func() {
					defer close(joined)
					disposition, err := p.reconnectLeg(p.bindingCtx, 0, previous)
					done <- struct {
						disposition reconnectDisposition
						err         error
					}{disposition, err}
				}()
				defer func() { p.cancel(context.Canceled); <-joined; <-watched }()
				if until := <-entered; !until.Equal(deadline) {
					t.Fatal("replacement dialing reset its captured authority deadline", until, deadline)
				}
				time.Sleep(time.Until(deadline) - time.Nanosecond)
				synctest.Wait()
				select {
				case result := <-done:
					t.Fatal("replacement stopped before its original deadline", result.err)
				default:
				}
				if p.ctx.Err() != nil {
					t.Fatal("owner ended before the tested fence", context.Cause(p.ctx))
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				result := <-done
				// the watch and dial deadline can stop the owner in either order.
				// both outcomes must stop replacement without hiding another fault.
				stopped := result.disposition == retirePath || result.disposition == terminateConnection
				if !stopped || result.err == nil ||
					!failure.Only(result.err, ErrServiceConnection) && !failure.Only(result.err, context.Canceled) && !failure.Only(result.err, context.DeadlineExceeded) {
					t.Fatalf("replacement did not stop at its original deadline: disposition=%d error=%v", result.disposition, result.err)
				}
				p.mu.Lock()
				unchanged := p.paths[0].leg == previous && p.until.Equal(originalUntil) && p.preparedUntil.Equal(originalPrepared)
				ownerCurrent, deliveryCurrent, state := p.ownerCurrentLocked(), p.currentLocked(), p.recoveryState
				p.mu.Unlock()
				if !unchanged || deliveryCurrent {
					t.Fatal("expired reconnect installed a carrier or extended a fence")
				}
				if fence == "owner" {
					if p.ctx.Err() == nil || ownerCurrent {
						t.Fatal("reconnect extended expired owner authority")
					}
				} else if p.ctx.Err() != nil || !ownerCurrent || state != connectorRebinding {
					t.Fatal("installation expiry retired valid owner authority instead of fencing delivery", context.Cause(p.ctx))
				}
			})
		})
	}
}
