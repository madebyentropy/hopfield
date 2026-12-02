package observability

import (
	"context"

	"go.opentelemetry.io/otel/metric"
)

// process-local reporting resources and durable report outcomes only. this
// boundary has no owner identifiers, network facts, event bodies, or SQL.
type ControlReportingSnapshot struct {
	Accepting                                                          bool
	ReservedBytes, ReservedEvents, Outstanding, Resolving, Active      int
	Pending, ActiveRequests                                            int
	LimitBytes, LimitEvents, LimitRequests, LimitWriters               int
	OldestWaitSeconds                                                  float64
	Submitted, Committed, Rejected, Canceled, Failed, Attempts, Splits uint64
	OwnerLookups, OwnerCacheHits                                       uint64
}

type controlReportingSource struct {
	snapshot func() ControlReportingSnapshot
}

// register only a passive in-memory source. scrapes must never acquire database
// connections, resolve owners, or inspect individual reports.
func (m *Metrics) RegisterControlReporting(source func() ControlReportingSnapshot) {
	m.reportingSource.Store(&controlReportingSource{snapshot: source})
}

func (m *Metrics) initControlReporting() {
	type instrument struct {
		name, help string
		counter    bool
		value      func(ControlReportingSnapshot) float64
	}
	definitions := []instrument{
		{"reserved_bytes", "Reporting admission bytes reserved for resolving, queued, and active work, including transaction scratch; not RSS.", false, func(s ControlReportingSnapshot) float64 { return float64(s.ReservedBytes) }},
		{"reserved_events", "Reporting events reserved across resolving, queued, and active work.", false, func(s ControlReportingSnapshot) float64 { return float64(s.ReservedEvents) }},
		{"requests_outstanding", "Reporting requests reserved across resolving, queued, and active work.", false, func(s ControlReportingSnapshot) float64 { return float64(s.Outstanding) }},
		{"requests_resolving", "Bounded reporting requests resolving immutable ownership before queuing.", false, func(s ControlReportingSnapshot) float64 { return float64(s.Resolving) }},
		{"requests_pending", "Reporting requests waiting without a database connection.", false, func(s ControlReportingSnapshot) float64 { return float64(s.Pending) }},
		{"requests_active", "Reporting requests in active writer batches, not completed application requests.", false, func(s ControlReportingSnapshot) float64 { return float64(s.ActiveRequests) }},
		{"writers_active", "Active reporting flushes, with at most one per saved owner.", false, func(s ControlReportingSnapshot) float64 { return float64(s.Active) }},
		{"oldest_wait_seconds", "Age of the oldest queued reporting request; excludes active writes.", false, func(s ControlReportingSnapshot) float64 { return s.OldestWaitSeconds }},
		{"limit_bytes", "Process-local reporting admission-byte limit, not a database or RSS limit.", false, func(s ControlReportingSnapshot) float64 { return float64(s.LimitBytes) }},
		{"limit_events", "Process-local outstanding reporting-event limit.", false, func(s ControlReportingSnapshot) float64 { return float64(s.LimitEvents) }},
		{"limit_requests", "Process-local outstanding reporting-request limit.", false, func(s ControlReportingSnapshot) float64 { return float64(s.LimitRequests) }},
		{"limit_writers", "Process-local reporting writer limit, independent of connection capacity.", false, func(s ControlReportingSnapshot) float64 { return float64(s.LimitWriters) }},
		{"requests_admitted_total", "Reporting requests admitted to bounded memory; not an authorization or commit result.", true, func(s ControlReportingSnapshot) float64 { return float64(s.Submitted) }},
		{"requests_committed_total", "Reporting requests acknowledged after a committed write or verified duplicates; not application success.", true, func(s ControlReportingSnapshot) float64 { return float64(s.Committed) }},
		{"requests_rejected_total", "Reporting requests rejected by process or saved-owner capacity.", true, func(s ControlReportingSnapshot) float64 { return float64(s.Rejected) }},
		{"requests_canceled_total", "Reporting requests canceled by their caller or queue shutdown, including races with independent failures.", true, func(s ControlReportingSnapshot) float64 { return float64(s.Canceled) }},
		{"requests_failed_total", "Reporting requests with non-cancellation failures; includes independent failures joined with cancellation.", true, func(s ControlReportingSnapshot) float64 { return float64(s.Failed) }},
		{"write_attempts_total", "Reporting write attempts, including bounded split attempts; excludes owner lookups.", true, func(s ControlReportingSnapshot) float64 { return float64(s.Attempts) }},
		{"batch_splits_total", "One-time splits of known rejected or rolled-back reporting batches; excludes uncertain commits and cleanup failures.", true, func(s ControlReportingSnapshot) float64 { return float64(s.Splits) }},
		{"owner_lookups_total", "Immutable ownership lookups before queue insertion; includes cold-cache work and excludes sender authorization.", true, func(s ControlReportingSnapshot) float64 { return float64(s.OwnerLookups) }},
		{"owner_cache_hits_total", "Immutable owner grouping lookups reused from the bounded cache; not authorization or write success.", true, func(s ControlReportingSnapshot) float64 { return float64(s.OwnerCacheHits) }},
	}
	var instruments []metric.Observable
	var observe []func(metric.Observer, ControlReportingSnapshot)
	for _, definition := range definitions {
		name := "tnl_control_reporting_" + definition.name
		kind := KindGauge
		if definition.counter {
			kind = KindCounter
		}
		describe(m.meter, name, definition.help, kind, nil)
		if definition.counter {
			value, err := m.meter.Float64ObservableCounter(name, metric.WithDescription(definition.help))
			if err != nil {
				panic(err)
			}
			instruments = append(instruments, value)
			observe = append(observe, func(o metric.Observer, s ControlReportingSnapshot) { o.ObserveFloat64(value, definition.value(s)) })
		} else {
			value, err := m.meter.Float64ObservableGauge(name, metric.WithDescription(definition.help))
			if err != nil {
				panic(err)
			}
			instruments = append(instruments, value)
			observe = append(observe, func(o metric.Observer, s ControlReportingSnapshot) { o.ObserveFloat64(value, definition.value(s)) })
		}
	}
	if _, err := m.meter.RegisterCallback(func(_ context.Context, observer metric.Observer) error {
		source := m.reportingSource.Load()
		if source == nil {
			return nil
		}
		snapshot := source.snapshot()
		for _, record := range observe {
			record(observer, snapshot)
		}
		return nil
	}, instruments...); err != nil {
		panic(err)
	}
}
