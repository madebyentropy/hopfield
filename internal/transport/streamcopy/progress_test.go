package streamcopy

import (
	"errors"
	"net"
	"testing"
	"testing/synctest"
)

func TestCopyProgressPrecedesAbortAndJoinsBothDirections(t *testing.T) {
	for _, firstLeft := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			a, b := net.Pipe()
			left, right := &failingConn{Conn: a}, &failingConn{Conn: b}
			failure := errors.New("first direction failed")
			if firstLeft {
				left.readErr = failure
			} else {
				right.readErr = failure
			}
			calls := 0
			done := make(chan error, 1)
			go func() {
				_, err := CopyWithProgress(left, right, nil, nil, func(direction bool) {
					calls++
					if direction != firstLeft || left.closed.Load() || right.closed.Load() {
						t.Error("first direction observation was late or incorrect")
					}
				})
				done <- err
			}()
			if err := <-done; !errors.Is(err, failure) {
				t.Fatalf("lost first failure: %v", err)
			}
			if calls != 1 || !left.closed.Load() || !right.closed.Load() {
				t.Fatal("progress repeated or failed to abort the other direction")
			}
		})
	}
}
