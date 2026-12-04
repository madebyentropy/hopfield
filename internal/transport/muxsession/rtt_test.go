package muxsession

import (
	"testing"
	"time"
)

func TestRTTObservationDoesNotRenewUnchangedOrOldSamples(t *testing.T) {
	var observation rttObservation
	now := time.Now()
	if got := observation.sample(0, 0, now); got.Duration != 0 {
		t.Fatal(got)
	}
	now = now.Add(time.Second)
	if got := observation.sample(time.Millisecond, time.Millisecond, now); got.Duration != time.Millisecond || !got.ObservedAt.Equal(now.Add(-time.Second)) {
		t.Fatal(got)
	}
	if got := observation.sample(time.Millisecond, time.Millisecond, now.Add(RTTMaxAge)); got.Duration != 0 {
		t.Fatal("stale estimate renewed", got)
	}
	if got := observation.sample(2*time.Millisecond, 2*time.Millisecond, now.Add(RTTMaxAge+time.Second)); got.Duration == 0 {
		t.Fatal("new estimate omitted", got)
	}
	var first rttObservation
	if got := first.sample(time.Millisecond, time.Millisecond, now); got.Duration != 0 {
		t.Fatal("first read invented timestamp", got)
	}
	if got := first.sample(2*time.Millisecond, 2*time.Millisecond, now.Add(2*RTTMaxAge)); got.Duration != 0 {
		t.Fatal("sparse read presented old lower bound as fresh", got)
	}
}
