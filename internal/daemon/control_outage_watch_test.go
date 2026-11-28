package daemon

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	clientcontrol "github.com/madebyentropy/tnl/internal/client/control"
	publisherservice "github.com/madebyentropy/tnl/internal/publisher/service"
	"github.com/madebyentropy/tnl/internal/security/credentials"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

type outageWatchControl struct {
	publisherservice.RunControl
	wait func(context.Context, controlv1.PublisherWatchRun) (controlv1.PublisherWatchChange, error)
}

func (c outageWatchControl) WaitPublisherRun(ctx context.Context, scope controlv1.PublisherWatchRun) (controlv1.PublisherWatchChange, error) {
	return c.wait(ctx, scope)
}

func TestOutageGateBlocksPublisherWatch(t *testing.T) {
	gate := &outageTrafficGate{refusals: make(map[string]int)}
	gate.transition(true)
	control := outagePublisherControl{gate: gate, RunControl: outageWatchControl{
		wait: func(context.Context, controlv1.PublisherWatchRun) (controlv1.PublisherWatchChange, error) {
			t.Error("publisher watch bypassed the outage")
			return controlv1.PublisherWatchChange{}, nil
		},
	}}
	if _, err := control.WaitPublisherRun(t.Context(), controlv1.PublisherWatchRun{}); !errors.Is(err, clientcontrol.ErrUnavailable) {
		t.Fatal("blocked watch lost its unavailable result", err)
	}
	if gate.refusals["publisher-watch"] != 1 {
		t.Fatal("watch refusal was not observed")
	}
	// the nil embedded control would panic if confirmation bypassed this gate.
	if err := control.ConfirmConnectorPeerPairPrepared(t.Context(), "service", "run", "pair",
		controlv1.ConnectorPeerPairPrepared{}, credentials.ServiceRunToken("token")); !errors.Is(err, clientcontrol.ErrUnavailable) {
		t.Fatal("installation confirmation bypassed the outage", err)
	}
	if gate.refusals["publisher-confirmation"] != 1 {
		t.Fatal("installation confirmation refusal was not observed")
	}
}

func TestOutageGateJoinsInFlightPublisherWatch(t *testing.T) {
	independent := errors.New("independent watch failure")
	for _, test := range []struct {
		name string
		err  error
	}{{"success", nil}, {"canceled", context.Canceled}, {"independent", independent}} {
		for _, recoverFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/recover=%t", test.name, recoverFirst), func(t *testing.T) {
				ctx, finish := context.WithTimeout(t.Context(), 5*time.Second)
				defer finish()
				gate := &outageTrafficGate{refusals: make(map[string]int)}
				entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
				control := outagePublisherControl{gate: gate, RunControl: outageWatchControl{
					wait: func(call context.Context, _ controlv1.PublisherWatchRun) (controlv1.PublisherWatchChange, error) {
						close(entered)
						<-call.Done()
						close(canceled)
						select {
						case <-release:
						case <-ctx.Done():
						}
						return controlv1.PublisherWatchChange{ConnectorRevision: 123}, test.err
					},
				}}
				done := make(chan error, 1)
				joined := make(chan struct{})
				go func() {
					defer close(joined)
					notice, err := control.WaitPublisherRun(ctx, controlv1.PublisherWatchRun{})
					if notice.ConnectorRevision != 0 {
						t.Error("watch returned a result across the outage")
					}
					done <- err
				}()
				t.Cleanup(func() { finish(); <-joined })
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				gate.transition(true)
				select {
				case <-canceled:
				case <-ctx.Done():
					t.Fatal("outage did not interrupt the in-flight watch", ctx.Err())
				}
				select {
				case <-done:
					t.Fatal("outage returned before the watch joined")
				default:
				}
				if recoverFirst {
					gate.transition(false)
				}
				close(release)
				select {
				case err := <-done:
					if !errors.Is(err, clientcontrol.ErrUnavailable) || test.err == independent && !errors.Is(err, independent) {
						t.Fatal("outage lost unavailability or an independent failure", err)
					}
				case <-ctx.Done():
					t.Fatal("watch did not join", ctx.Err())
				}
			})
		}
	}
}
