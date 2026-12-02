package observability

import (
	"strings"
	"testing"
)

func TestControlReportingMetricsArePassiveAndUnscoped(t *testing.T) {
	m := New("control")
	calls := 0
	m.RegisterControlReporting(func() ControlReportingSnapshot {
		calls++
		return ControlReportingSnapshot{
			ReservedBytes: 1024, ReservedEvents: 3, Outstanding: 2, Pending: 1, ActiveRequests: 1, Active: 1,
			LimitBytes: 16 << 20, LimitEvents: 8192, LimitRequests: 512, LimitWriters: 2,
			Submitted: 7, Committed: 4, Failed: 1, OwnerLookups: 2, OwnerCacheHits: 5,
		}
	})
	for _, spec := range m.InstrumentDefinitions() {
		if !strings.HasPrefix(spec.Name, "tnl_control_reporting_") {
			continue
		}
		for _, key := range spec.Dimensions {
			if key != MetricOverflow.key() {
				t.Fatal("reporting metric acquired a scoped dimension", spec.Name, key)
			}
		}
	}
	family := metricFamily(t, m, "tnl_control_reporting_reserved_bytes")
	if calls == 0 || len(family.Metric) != 1 || family.Metric[0].GetGauge().GetValue() != 1024 {
		t.Fatal("reporting collection lost its passive snapshot")
	}
	committed := metricFamily(t, m, "tnl_control_reporting_requests_committed_total")
	if len(committed.Metric) != 1 || committed.Metric[0].GetCounter().GetValue() != 4 {
		t.Fatal("reporting collection replaced durable acknowledgements with admission")
	}
}
