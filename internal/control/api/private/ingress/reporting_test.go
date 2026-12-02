package ingress

import (
	"context"
	"errors"
	"testing"

	"github.com/madebyentropy/tnl/internal/control/reporting"
	controlstate "github.com/madebyentropy/tnl/internal/control/state"
)

func TestReportingCapacityAndCanceledCleanupRemainDistinct(t *testing.T) {
	private := errors.New("private independent failure")
	for _, err := range []error{reporting.ErrFull, reporting.ErrClosed} {
		reported := false
		status, _, _ := storeProblem(err, func(error) { reported = true })
		if status != 503 || reported {
			t.Fatal("expected reporting overload was logged as an internal fault")
		}
	}
	status, _, _ := storeProblem(errors.Join(controlstate.ErrIngressLeaseStale, private), func(error) {})
	if status != 500 {
		t.Fatal("stale ingress reporting authority hid an independent failure", status)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	fault := &controlstate.RollbackFailure{OperationErr: context.Canceled, RollbackErr: private}
	var reported error
	s := service{report: func(err error) { reported = err }}
	if err := s.privateStateError(ctx, fault); err == nil || errors.Is(err, context.Canceled) || !errors.Is(reported, private) {
		t.Fatal("cancellation replaced independent reporting cleanup", err)
	}
}
