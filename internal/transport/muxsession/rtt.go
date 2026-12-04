package muxsession

import (
	"sync"
	"time"
)

const RTTMaxAge = time.Minute

type RTTSample struct {
	Duration   time.Duration
	ObservedAt time.Time
}

// RTTReporter reads the transport's existing estimator without sending a probe.
type RTTReporter interface{ RTT() RTTSample }

// neither transport exposes a sample timestamp. a changed estimate proves an
// update since the previous read, whose time is a conservative freshness bound.
// constructors establish the baseline before tunnel authentication. unchanged
// estimates eventually expire; sparse reads cannot establish recent freshness.
type rttObservation struct {
	mu                 sync.Mutex
	last, smooth       time.Duration
	readAt, observedAt time.Time
}

func (o *rttObservation) read(estimate func() (time.Duration, time.Duration)) RTTSample {
	o.mu.Lock()
	defer o.mu.Unlock()
	// serialize the estimate reads as well as their bookkeeping. the lower
	// freshness bound must precede the read, even for concurrent HTTP requests.
	now := time.Now()
	last, smooth := estimate()
	return o.sample(last, smooth, now)
}

// the caller serializes estimate reads and updates under mu.
func (o *rttObservation) sample(last, smooth time.Duration, now time.Time) RTTSample {
	if last != o.last || smooth != o.smooth {
		o.observedAt = o.readAt
	}
	o.last, o.smooth, o.readAt = last, smooth, now
	if last <= 0 || smooth <= 0 || o.observedAt.IsZero() || now.Sub(o.observedAt) > RTTMaxAge {
		return RTTSample{}
	}
	return RTTSample{Duration: smooth, ObservedAt: o.observedAt}
}

func (s *quicSession) RTT() RTTSample {
	if s.Err() != nil {
		return RTTSample{}
	}
	return s.rtt.read(func() (time.Duration, time.Duration) {
		stats := s.connection.ConnectionStats()
		return stats.LatestRTT, stats.SmoothedRTT
	})
}

func (s *yamuxSession) RTT() RTTSample {
	if s.Err() != nil {
		return RTTSample{}
	}
	return s.rtt.read(func() (time.Duration, time.Duration) {
		value := s.session.RTT()
		return value, value
	})
}
