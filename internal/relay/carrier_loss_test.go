package relay

import (
	"context"
	"testing"
	"testing/synctest"
)

func TestCarrierLossUnregisterJoinsRunningReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		carrier, cancel := context.WithCancel(t.Context())
		defer cancel()
		paths := &streamLifetime{carrier: carrier}
		started, release := make(chan struct{}), make(chan struct{})
		unregister := paths.onCarrierLoss(func() {
			close(started)
			<-release
		})
		cancel()
		<-started
		joined := make(chan struct{})
		go func() { unregister(); close(joined) }()
		synctest.Wait()
		select {
		case <-joined:
			t.Fatal("visitor returned while its reset was still running")
		default:
		}
		close(release)
		<-joined
	})
}

func TestCarrierLossUnregisterPreventsLaterReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		carrier, cancel := context.WithCancel(t.Context())
		defer cancel()
		paths := &streamLifetime{carrier: carrier}
		reset := false
		unregister := paths.onCarrierLoss(func() { reset = true })
		unregister()
		cancel()
		synctest.Wait()
		if reset {
			t.Fatal("completed visitor was reset by a later carrier loss")
		}
	})
}
