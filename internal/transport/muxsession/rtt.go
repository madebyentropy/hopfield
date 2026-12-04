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
// the first read establishes a baseline; unchanged estimates eventually expire.
type rttObservation struct {
	mu                 sync.Mutex
	last, smooth       time.Duration
	readAt, observedAt time.Time
}

func (o *rttObservation) sample(last, smooth time.Duration, now time.Time) RTTSample {
	o.mu.Lock()
	defer o.mu.Unlock()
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
	stats := s.connection.ConnectionStats()
	return s.rtt.sample(stats.LatestRTT, stats.SmoothedRTT, time.Now())
}

func (s *yamuxSession) RTT() RTTSample {
	if s.Err() != nil {
		return RTTSample{}
	}
	value := s.session.RTT()
	return s.rtt.sample(value, value, time.Now())
}
