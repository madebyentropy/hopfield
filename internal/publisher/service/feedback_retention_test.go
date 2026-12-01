package service

import (
	"context"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/security/credentials"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

type demoRetentionControl struct{ *readyAuthorityControl }

func (c demoRetentionControl) CreateServiceRunPreview(_ context.Context, service, run string, number int64, token credentials.ServiceRunToken) (controlv1.Preview, error) {
	if service != c.prep.ServiceId || run != c.prep.ServiceRunId || number != c.prep.RunNumber || token.String() != c.prep.RunToken {
		return controlv1.Preview{}, ErrPrivateStream
	}
	return controlv1.Preview{Id: "pv_0123456789abcdefghijkl", SchemaVersion: 1, ServiceIds: []string{service}}, nil
}

type demoRetentionState struct {
	LocalState
	renewed chan time.Time
}

func (s demoRetentionState) RefreshDemoFeedbackRetention(ctx context.Context, preview string, until time.Time) error {
	if preview != "pv_0123456789abcdefghijkl" {
		return ErrPrivateStream
	}
	if err := s.LocalState.RefreshDemoFeedbackRetention(ctx, preview, until); err != nil {
		return err
	}
	select {
	case s.renewed <- until:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

func TestDemoFeedbackRetentionRenewsWithoutAReviewer(t *testing.T) {
	cfg, control, _ := readyAuthorityFixture(t)
	close(control.release)
	state := demoRetentionState{LocalState: cfg.State, renewed: make(chan time.Time, 16)}
	cfg.State, cfg.Control = state, demoRetentionControl{control}
	cfg.Demo, cfg.Feedback, cfg.ProjectService = true, true, "demo"
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var result error
	go func() { defer close(done); result = Publish(ctx, cfg) }()
	defer func() {
		cancel()
		<-done
		if result != nil {
			t.Error(result)
		}
	}()
	first := awaitReadyAuthority(t, state.renewed, done, &result)
	next := awaitReadyAuthority(t, state.renewed, done, &result)
	if !first.After(time.Now()) || !next.After(first) {
		t.Fatal("demo retention did not follow successive publisher leases", first, next)
	}
}
