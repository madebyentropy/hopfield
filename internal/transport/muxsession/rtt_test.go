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

func TestRTTFirstObservationUsesTransportConstructorBaseline(t *testing.T) {
	for name, pair := range map[string]pairFactory{"quic": newQUICPair, "wss": newWebSocketPair} {
		t.Run(name, func(t *testing.T) {
			before := time.Now()
			client, server := pair(t)
			var baseline *rttObservation
			var estimate func() (time.Duration, time.Duration)
			switch client := client.(type) {
			case *quicSession:
				baseline = &client.rtt
				estimate = func() (time.Duration, time.Duration) {
					stats := client.connection.ConnectionStats()
					return stats.LatestRTT, stats.SmoothedRTT
				}
			case *yamuxSession:
				baseline = &client.rtt
				estimate = func() (time.Duration, time.Duration) {
					value := client.session.RTT()
					return value, value
				}
			default:
				t.Fatal("unexpected transport")
			}
			at := baseline.readAt
			if at.Before(before) || at.After(time.Now()) || !baseline.observedAt.IsZero() {
				t.Fatal("constructor missed the baseline or invented an observation", at, baseline.observedAt)
			}
			// exchange normal stream bytes until the transport records an update.
			// the application has not yet read RTT; no explicit probe is sent.
			deadline := time.Now().Add(5 * time.Second)
			for {
				assertRoundTrip(t, client, server, "authentication traffic")
				last, smooth := estimate()
				if last > 0 && smooth > 0 && (last != baseline.last || smooth != baseline.smooth) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("transport did not update its existing estimator")
				}
			}
			sample := client.(RTTReporter).RTT()
			if sample.Duration <= 0 || !sample.ObservedAt.Equal(at) {
				t.Fatal("first observation discarded an update since construction", sample, at)
			}
			_ = client.Close()
			if sample := client.(RTTReporter).RTT(); sample != (RTTSample{}) {
				t.Fatal("closed transport retained RTT", sample)
			}
		})
	}
}
