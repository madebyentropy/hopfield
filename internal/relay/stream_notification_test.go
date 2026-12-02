package relay

import (
	"context"
	"errors"
	"net"
	"testing"
)

func TestStreamLifetimeDoesNotAllocateUnusedNotifications(t *testing.T) {
	owner := newStreamLifetime(nil)
	if owner.changed != nil {
		t.Fatal("new owner allocated an unused notification")
	}
	for _, fail := range []bool{false, true} {
		left, right := net.Pipe()
		defer left.Close()
		defer right.Close()
		if err := owner.beginOpen(); err != nil {
			t.Fatal(err)
		}
		var openErr error
		if fail {
			openErr = errors.New("publisher rejected stream")
		}
		tracked, err := owner.finishOpen(left, openErr)
		if fail {
			if tracked != nil || !errors.Is(err, openErr) {
				t.Fatal("rejected open changed", tracked, err)
			}
		} else {
			if err != nil {
				t.Fatal(err)
			}
			if owner.changed != nil {
				t.Fatal("admitted stream allocated an unused notification")
			}
			if err := tracked.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if owner.changed != nil || owner.opening != 0 || len(owner.streams) != 0 {
			t.Fatal("completed stream retained work or an unused notification")
		}
	}
}

func TestStreamLifetimeBroadcastWakesConcurrentDrains(t *testing.T) {
	for _, closeOwner := range []bool{false, true} {
		name := "release"
		if closeOwner {
			name = "close"
		}
		t.Run(name, func(t *testing.T) {
			c, _, _, _ := privateLifecycleFixture(t)
			left, right := net.Pipe()
			defer right.Close()
			if err := c.paths.beginOpen(); err != nil {
				t.Fatal(err)
			}
			stream, err := c.paths.finishOpen(left, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			var drains []<-chan error
			for range 2 {
				waiting := &waitingDrainContext{Context: t.Context(), waiting: make(chan struct{})}
				drains = append(drains, relayWorker(t, func() { _ = c.paths.Close() }, func() error {
					return c.paths.Drain(waiting)
				}))
				relayAwait(t, waiting.waiting)
			}
			c.paths.mu.Lock()
			waiting := c.paths.changed
			c.paths.mu.Unlock()
			if waiting == nil {
				t.Fatal("drain did not install a notification before waiting")
			}
			if closeOwner {
				if err := c.paths.Close(); err != nil {
					t.Fatal(err)
				}
			} else if err := stream.Close(); err != nil {
				t.Fatal(err)
			}
			for _, drain := range drains {
				err := relayAwait(t, drain)
				if closeOwner && !errors.Is(err, net.ErrClosed) || !closeOwner && err != nil {
					t.Fatal("concurrent drain did not observe its close boundary", err)
				}
			}
			select {
			case <-waiting:
			default:
				t.Fatal("notification did not broadcast")
			}
			c.paths.mu.Lock()
			unused := c.paths.changed
			c.paths.mu.Unlock()
			if unused != nil {
				t.Fatal("completed drains retained an unused notification")
			}
		})
	}
}

func TestStreamLifetimeNotificationGenerationCannotLoseRelease(t *testing.T) {
	c, _, _, _ := privateLifecycleFixture(t)
	if err := c.paths.beginOpen(); err != nil {
		t.Fatal(err)
	}
	c.paths.mu.Lock()
	first := c.paths.waitChannelLocked()
	c.paths.notifyLocked()
	second := c.paths.waitChannelLocked()
	c.paths.mu.Unlock()
	if first == second {
		t.Fatal("broadcast reused its closed notification generation")
	}
	select {
	case <-first:
	default:
		t.Fatal("old generation was not signaled")
	}
	select {
	case <-second:
		t.Fatal("next generation was already signaled")
	default:
	}
	openErr := context.Canceled
	if _, err := c.paths.finishOpen(nil, openErr); !errors.Is(err, openErr) {
		t.Fatal(err)
	}
	relayAwait(t, second)
	if c.paths.changed != nil {
		t.Fatal("release preallocated another notification generation")
	}
}
