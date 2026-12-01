package stream

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	clientcontrol "github.com/madebyentropy/tnl/internal/client/control"
	"github.com/madebyentropy/tnl/internal/transport/muxsession"
	"github.com/madebyentropy/tnl/internal/transport/tunnel"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
	"github.com/madebyentropy/tnl/pkg/protocol/tunnelv1"
)

type terminalDenialStream struct{ net.Conn }

func (s terminalDenialStream) CloseWrite() error  { return s.Close() }
func (s terminalDenialStream) Reset(uint32) error { return s.Close() }

type terminalDenialSession struct {
	muxsession.Session
	stream muxsession.Stream
}

func (s terminalDenialSession) OpenStream(context.Context) (muxsession.Stream, error) {
	return s.stream, nil
}
func (s terminalDenialSession) AcceptStream(context.Context) (muxsession.Stream, error) {
	return s.stream, nil
}

func TestConnectorTerminalDenialFencesOnlyUnenteredWork(t *testing.T) {
	for _, entered := range []bool{false, true} {
		t.Run(map[bool]string{false: "denied before entry", true: "denied after entry"}[entered], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newOwnerStopFixture(t)
				p := f.p
				setup, finish := context.WithTimeout(t.Context(), time.Second)
				defer finish()
				left, right := net.Pipe()
				defer left.Close()
				decoded := make(chan tunnelv1.ConnectorVisitorTerminalRequest, 1)
				serverReady := make(chan error, 1)
				serverDone := make(chan struct{})
				go func() {
					defer close(serverDone)
					control, err := tunnel.AcceptConnectorPermissionControl(setup, terminalDenialSession{stream: terminalDenialStream{right}})
					serverReady <- err
					if err != nil {
						return
					}
					message, err := tunnelv1.ReadConnectorControlMessage(control)
					if err == nil {
						decoded <- message.(tunnelv1.ConnectorVisitorAbort).TerminalRequest()
					}
				}()
				defer func() {
					_ = right.Close()
					<-serverDone
				}()
				var err error
				p.permissions, err = tunnel.OpenConnectorPermissionControl(p.packetCtx, setup,
					terminalDenialSession{stream: terminalDenialStream{left}}, connectorTestControlScope())
				if err != nil {
					t.Fatal(err)
				}
				defer p.permissions.Close()
				// the client can read the hello before the server clears its setup
				// deadline. do not close the pipe while the server is still doing that.
				if err := <-serverReady; err != nil {
					t.Fatal(err)
				}
				denial := &clientcontrol.ProblemError{Status: http.StatusForbidden, Problem: controlv1.Problem{Code: controlv1.Forbidden}}
				use := &connectorUse{admitted: true, until: p.until, terminalKey: tunnelv1.ConnectorVisitorTerminalKey{
					VisitorConnectionID: "vc_aaaaaaaaaaaaaaaaaaaaaa", DeliveryGeneration: 1}}
				started := time.Now()
				if !entered {
					p.observeControlDenial(denial)
					p.cancel(denial)
				}
				done := make(chan error, 1)
				go func() { done <- p.terminalUse(use, context.Canceled) }()
				if entered {
					request := <-decoded
					if request.Key != use.terminalKey || request.TerminalNumber != 1 {
						t.Fatal("terminal request lost its exact admission", request)
					}
					p.observeControlDenial(denial)
					p.cancel(denial)
				}
				result := <-done
				if entered {
					if !errors.Is(result, context.DeadlineExceeded) || !errors.Is(p.useErr, context.DeadlineExceeded) ||
						time.Since(started) != 5*time.Second {
						t.Fatal("later denial hid entered missing-result failure or changed its bound", result, p.useErr)
					}
				} else {
					if result != context.Canceled || context.Cause(p.ctx) != denial || p.useErr != nil || !time.Now().Equal(started) {
						t.Fatal("denied authority entered terminal work or lost its serving result", result, p.useErr, time.Since(started))
					}
					if err := p.terminalUse(use, nil); !errors.Is(err, denial) || !errors.Is(err, ErrServiceConnection) {
						t.Fatal("denial fabricated successful completion", err)
					}
					select {
					case request := <-decoded:
						t.Fatal("revoked owner sent a new terminal request", request)
					default:
					}
					if err := p.Close(p.cleanup.context()); err != nil || f.retirements != 1 {
						t.Fatal("unentered terminal work consumed signed retirement's original budget", err, f.retirements)
					}
				}
			})
		})
	}
}

func TestConnectorReceivedDenialRemainsServingFailureThroughJoinedCleanup(t *testing.T) {
	for _, boundary := range []string{"clean", "physical", "retirement", "joined result", "foreign owner"} {
		t.Run(boundary, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newOwnerStopFixture(t)
				p := f.p
				second := &tunnel.ProtocolError{Code: tunnelv1.Unauthenticated}
				received := &connectorReceivedLegDenial{owner: p, err: second}
				independent := errors.New("independent joined cleanup")
				var result error = received
				switch boundary {
				case "physical":
					p.session.(*actionExpirySession).err = &muxsession.QUICTransportCloseError{Err: independent}
				case "retirement":
					f.retireErr = independent
				case "joined result":
					result = errors.Join(received, independent)
				case "foreign owner":
					received.owner = &connectorConnection{}
				}
				p.cancel(f.cause)
				p.recordLegRecoveryFailure(result, context.Cause(p.ctx))
				operation, cleanup := p.close(p.cleanup.context())
				if boundary == "joined result" || boundary == "foreign owner" {
					if operation != nil || !errors.Is(cleanup, second) {
						t.Fatal("joined or foreign operation acquired serving-only provenance", operation, cleanup)
					}
				} else if !errors.Is(operation, second) {
					t.Fatal("completed serving denial was erased", operation, cleanup)
				}
				if boundary == "clean" {
					if cleanup != nil {
						t.Fatal("received serving denial became failed cleanup", cleanup)
					}
				} else if boundary != "foreign owner" && !errors.Is(cleanup, independent) {
					t.Fatal("serving denial hid physical or retirement failure", cleanup)
				}
				if err := p.Close(p.cleanup.context()); !errors.Is(err, second) ||
					context.Cause(p.ctx) != f.cause || f.retirements != 1 {
					t.Fatal("direct close lost either serving decision or repeated retirement", err, f.retirements)
				}
			})
		})
	}
}

func TestConnectorControlDenialRacingStopRemainsServingFailure(t *testing.T) {
	for _, joined := range []bool{false, true} {
		t.Run(map[bool]string{false: "denial", true: "denial and cleanup"}[joined], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newOwnerStopFixture(t)
				p := f.p
				signer, run, pair, _, _ := rebindFixture(t)
				p.signer, p.run, p.pair = signer, run, pair
				p.highWater = pair.DeliveryGeneration
				p.recoveryState = connectorInspecting
				denied := &clientcontrol.ProblemError{Status: http.StatusForbidden, Problem: controlv1.Problem{Code: controlv1.Forbidden}}
				independent := errors.New("independent control cleanup")
				var received error = denied
				if joined {
					received = errors.Join(received, &CleanupError{Err: independent})
				}
				retirement := p.config.Control
				p.config.Control = denialRaceControl{Control: retirement, call: func() error {
					p.cancel(context.Canceled)
					return received
				}}
				result := p.recoverBinding()
				if !errors.Is(result.err, denied) || result.retry {
					t.Fatal("control denial was lost or retried", result.err)
				}
				p.recordLegRecoveryFailure(result.err, context.Cause(p.ctx))
				operation, cleanup := p.close(p.cleanup.context())
				if joined {
					if !errors.Is(cleanup, independent) || !errors.Is(cleanup, denied) {
						t.Fatal("joined control failure lost an independent cause", operation, cleanup)
					}
				} else if !errors.Is(operation, denied) || !errors.Is(operation, ErrServiceConnection) || cleanup != nil {
					t.Fatal("received authority denial became a resource cleanup failure", operation, cleanup)
				}
				if f.retirements != 1 {
					t.Fatal("denial skipped signed retirement", f.retirements)
				}
			})
		})
	}
}

type denialRaceControl struct {
	Control
	call func() error
}

func (c denialRaceControl) RebindConnectorPeerPair(context.Context, string, string, controlv1.ConnectorPeerPairRebindRequest) (controlv1.ConnectorPeerPairRebindState, error) {
	return controlv1.ConnectorPeerPairRebindState{}, c.call()
}

func (c denialRaceControl) RenewConnectorPeerPair(context.Context, string, controlv1.ConnectorPeerPairRequest) (controlv1.ConnectorPeerPairRenewal, error) {
	return controlv1.ConnectorPeerPairRenewal{}, c.call()
}

func TestConnectorRenewalRetainsDenialAndIndependentFailureAfterStop(t *testing.T) {
	for _, joined := range []bool{false, true} {
		t.Run(map[bool]string{false: "denial", true: "denial and cleanup"}[joined], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newOwnerStopFixture(t)
				p := f.p
				signer, run, pair, _, _ := rebindFixture(t)
				p.signer, p.run, p.pair = signer, run, pair
				p.recover = make(chan struct{}, 1)
				p.run.PairReady = &controlv1.ConnectorPeerPairReady{PublisherIdentityId: pair.PublisherIdentityId, Relays: pair.Relays}
				denied := &clientcontrol.ProblemError{Status: http.StatusForbidden, Problem: controlv1.Problem{Code: controlv1.Forbidden}}
				physical := errors.New("independent renewal cleanup")
				var received error = denied
				if joined {
					received = errors.Join(received, &CleanupError{Err: physical})
				}
				retirement, calls := p.config.Control, 0
				p.config.Control = denialRaceControl{Control: retirement, call: func() error {
					calls++
					p.cancel(context.Canceled)
					return received
				}}
				p.servingWorkers.Go(p.refresh)
				p.servingWorkers.Wait()
				operation, cleanup := p.close(p.cleanup.context())
				if calls != 1 || p.terminalDenied == nil || f.retirements != 1 {
					t.Fatal("renewal lost its entered call, authority fence, or retirement", calls, f.retirements, operation, cleanup)
				}
				if joined {
					if !errors.Is(cleanup, denied) || !errors.Is(cleanup, physical) {
						t.Fatal("owner cancellation erased entered renewal failures", operation, cleanup)
					}
				} else if !errors.Is(operation, denied) || !errors.Is(operation, ErrServiceConnection) || cleanup != nil {
					t.Fatal("renewal denial became failed cleanup", operation, cleanup)
				}
			})
		})
	}
}

func TestConnectorRenewalJoinsItsOwnersServingStop(t *testing.T) {
	for _, kind := range []string{"owned stop", "owned cancellation", "received denial", "joined failure", "deadline", "typed cleanup", "foreign stop"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newOwnerStopFixture(t)
				p := f.p
				signer, run, pair, _, _ := rebindFixture(t)
				p.signer, p.run, p.pair = signer, run, pair
				p.recover = make(chan struct{}, 1)
				p.run.PairReady = &controlv1.ConnectorPeerPairReady{PublisherIdentityId: pair.PublisherIdentityId, Relays: pair.Relays}
				denied := &tunnel.ProtocolError{Code: tunnelv1.Unauthenticated}
				independent := errors.New("independent renewal failure")
				retirement, calls := p.config.Control, 0
				p.config.Control = renewalControl{Control: retirement, renew: func(ctx context.Context, _ string, _ controlv1.ConnectorPeerPairRequest) (controlv1.ConnectorPeerPairRenewal, error) {
					calls++
					// another leg's serving result cancels this entered control
					// request. the transport returns that exact cancellation cause.
					p.stopServing(fmt.Errorf("maintain connector leg: %w", denied))
					var result error = fmt.Errorf("control transport: %w", context.Cause(ctx))
					switch kind {
					case "owned cancellation":
						result = errors.Join(result, context.Canceled)
					case "received denial":
						result = denied
					case "joined failure":
						result = errors.Join(result, independent)
					case "deadline":
						result = errors.Join(result, context.DeadlineExceeded)
					case "typed cleanup":
						result = &CleanupError{Err: result}
					case "foreign stop":
						foreign := newOwnerStopFixture(t)
						foreign.p.stopServing(denied)
						result = context.Cause(foreign.p.ctx)
					}
					return controlv1.ConnectorPeerPairRenewal{}, result
				}}
				p.servingWorkers.Go(p.refresh)
				p.servingWorkers.Wait()
				operation, cleanup := p.close(p.cleanup.context())
				if calls != 1 || f.retirements != 1 || !errors.Is(operation, denied) {
					t.Fatal("renewal lost the serving failure, entered call, or retirement", operation, cleanup, calls, f.retirements)
				}
				if kind == "owned stop" || kind == "owned cancellation" {
					if cleanup != nil {
						t.Fatal("propagated owner stop became a failed resource close", cleanup)
					}
				} else if cleanup == nil || kind == "joined failure" && !errors.Is(cleanup, independent) {
					t.Fatal("owned stop erased an independent renewal result", operation, cleanup)
				}
			})
		})
	}
}
