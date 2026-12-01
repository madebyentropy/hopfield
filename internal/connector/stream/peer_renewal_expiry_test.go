package stream

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	clientcontrol "github.com/madebyentropy/tnl/internal/client/control"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

func TestConnectorRenewalAuthorityFencePreservesFailureProvenance(t *testing.T) {
	for _, kind := range []string{
		"authority fence", "independent deadline", "short call deadline", "caller deadline",
		"caller cancellation", "joined failure", "typed cleanup", "received denial", "denial with cleanup",
	} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newConnectorDeadlineOwner(t)
				until := time.Now().Add(time.Second)
				if kind == "short call deadline" || kind == "caller deadline" {
					until = time.Now().Add(10 * time.Second)
				}
				if kind == "caller deadline" {
					var stop context.CancelFunc
					p.ctx, stop = context.WithTimeout(p.ctx, time.Second)
					defer stop()
				}
				p.until, p.preparedUntil, p.reportedUntil = until, until, until
				p.run.ValidUntil, p.permission.ExpiresAt, p.pair.ExpiresAt = until, until, until
				p.pair.PublisherPreparedUntil = new(until)
				originalOpening := p.openings[0]
				independent := errors.New("independent renewal failure")
				denied := &clientcontrol.ProblemError{Status: http.StatusForbidden, Problem: controlv1.Problem{Code: controlv1.Forbidden}}
				calls := 0
				var returned error
				p.config.Control = renewalControl{renew: func(ctx context.Context, _ string, _ controlv1.ConnectorPeerPairRequest) (controlv1.ConnectorPeerPairRenewal, error) {
					calls++
					deadline, ok := ctx.Deadline()
					want := until
					if kind == "short call deadline" {
						want = time.Now().Add(2 * time.Second)
					} else if kind == "caller deadline" {
						want, _ = p.ctx.Deadline()
					}
					if !ok || !deadline.Equal(want) {
						t.Fatal("renewal changed the original bounded call deadline", deadline, want)
					}
					if kind == "caller cancellation" {
						p.cancel(context.Canceled)
					}
					<-ctx.Done()
					returned = context.Cause(ctx)
					switch kind {
					case "independent deadline":
						returned = context.DeadlineExceeded
					case "joined failure":
						returned = errors.Join(returned, independent)
					case "typed cleanup":
						returned = &CleanupError{Err: returned}
					case "received denial":
						returned = denied
					case "denial with cleanup":
						returned = errors.Join(denied, &CleanupError{Err: independent})
					}
					// the call's timer fires before the authority watcher publishes
					// its stop, matching the retained Linux expiry trace.
					if !until.After(time.Now()) {
						p.cancel(&connectorAuthorityExpiry{owner: p, until: until})
					}
					return controlv1.ConnectorPeerPairRenewal{}, returned
				}}
				err := p.refreshAuthority()
				p.recordLegRecoveryFailure(err, context.Cause(p.ctx))
				if calls != 1 || p.until != until || !reflect.DeepEqual(p.openings[0], originalOpening) {
					t.Fatal("expired renewal retried or installed authority", calls, err)
				}
				switch kind {
				case "authority fence":
					if p.useErr != nil || !errors.Is(p.servingErr, context.DeadlineExceeded) {
						t.Fatal("owned authority fence became resource cleanup or lost expiry", p.servingErr, p.useErr)
					}
				case "caller cancellation":
					if p.useErr != nil || p.servingErr != nil || !errors.Is(err, context.Canceled) {
						t.Fatal("pure caller cancellation became failed cleanup", err, p.servingErr, p.useErr)
					}
				case "caller deadline":
					if !errors.Is(err, context.DeadlineExceeded) || p.servingErr != nil || context.Cause(p.ctx) != context.DeadlineExceeded {
						t.Fatal("caller deadline was lost or became a local authority fence", err, p.servingErr)
					}
				case "received denial":
					if p.useErr != nil || !errors.Is(p.servingErr, denied) || p.terminalDenied == nil {
						t.Fatal("expiry erased the received denial or made it resource cleanup", p.servingErr, p.useErr)
					}
				default:
					if !errors.Is(p.useErr, returned) {
						t.Fatal("owned authority fence hid an independent failure", returned, p.servingErr, p.useErr)
					}
				}
			})
		})
	}
}
