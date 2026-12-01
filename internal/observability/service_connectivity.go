package observability

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/metric"
)

const ServiceConnectivityFreshness = 90 * time.Second

type ServiceConnectivitySnapshot struct {
	Starting, Redundant, Degraded, Disconnected  int64
	ConnectivityPending, RedundancyPending       int64
	OldestConnectivityLoss, OldestRedundancyLoss time.Time
	ObservedAt                                   time.Time
}

// ReplaceServiceConnectivity accepts a complete committed snapshot. a failed
// collection never changes this timestamp or turns missing data into zero.
func (m *Metrics) ReplaceServiceConnectivity(snapshot ServiceConnectivitySnapshot) {
	if m != nil {
		for {
			previous := m.serviceConnectivity.Load()
			if previous != nil && previous.ObservedAt.After(snapshot.ObservedAt) {
				return
			}
			if m.serviceConnectivity.CompareAndSwap(previous, &snapshot) {
				return
			}
		}
	}
}

func (m *Metrics) registerServiceConnectivity() {
	register := func(name, description string, keys ...MetricKey) metric.Float64ObservableGauge {
		describe(m.meter, name, description, KindGauge, nil, keys...)
		instrument, err := m.meter.Float64ObservableGauge(name, metric.WithDescription(description))
		if err != nil {
			panic(err)
		}
		return instrument
	}
	runs := register("tnl_control_service_runs_connectivity", "Distinct active service runs by sampled relay connectivity, not application availability. Use the newest fresh control snapshot, never sum replicas; absent after 90 seconds without a complete refresh.", connectivityState)
	pending := register("tnl_control_service_connectivity_recoveries_pending", "Previously ready service runs still lacking connectivity or redundancy at the last complete snapshot. Use the newest fresh control snapshot, never sum replicas.", recoveryKind)
	oldest := register("tnl_control_service_connectivity_oldest_loss_timestamp_seconds", "Oldest unresolved detected loss; zero when none. Detection is sampled, not exact network outage time. Use the newest fresh snapshot.", recoveryKind)
	observed := register("tnl_control_service_connectivity_observed_timestamp_seconds", "Last complete committed connectivity snapshot; zero before success. Maximum across control replicas.")
	_, err := m.meter.RegisterCallback(func(_ context.Context, observer metric.Observer) error {
		snapshot := m.serviceConnectivity.Load()
		if snapshot == nil {
			observer.ObserveFloat64(observed, 0)
			return nil
		}
		// one callback reads all gauges from the same immutable snapshot.
		observer.ObserveFloat64(observed, routingTimestamp(snapshot.ObservedAt))
		if time.Since(snapshot.ObservedAt) > ServiceConnectivityFreshness {
			return nil
		}
		for state, count := range map[string]int64{"starting": snapshot.Starting, "redundant": snapshot.Redundant, "degraded": snapshot.Degraded, "disconnected": snapshot.Disconnected} {
			observer.ObserveFloat64(runs, float64(count), metric.WithAttributeSet(metricDimensions([]MetricKey{connectivityState}, connectivityState.Dimension(state))))
		}
		for kind, count := range map[string]int64{"connectivity": snapshot.ConnectivityPending, "redundancy": snapshot.RedundancyPending} {
			observer.ObserveFloat64(pending, float64(count), metric.WithAttributeSet(metricDimensions([]MetricKey{recoveryKind}, recoveryKind.Dimension(kind))))
		}
		for kind, loss := range map[string]time.Time{"connectivity": snapshot.OldestConnectivityLoss, "redundancy": snapshot.OldestRedundancyLoss} {
			observer.ObserveFloat64(oldest, routingTimestamp(loss), metric.WithAttributeSet(metricDimensions([]MetricKey{recoveryKind}, recoveryKind.Dimension(kind))))
		}
		return nil
	}, runs, pending, oldest, observed)
	if err != nil {
		panic(err)
	}
	m.connectivityRecovery = newHistogram(m.meter, "tnl_control_service_connectivity_recovery_duration_seconds", "Completed sampled intervals from detected loss to restored relay connectivity or redundancy; no visitor-byte or application success claim. Emitted only by the committing collector.", []float64{1, 5, 10, 30, 60, 120, 300, 600, 1800, 3600, 21600, 86400}, recoveryKind)
	m.connectivityEnded = newCounter(m.meter, "tnl_control_service_connectivity_recoveries_ended_total", "Unresolved sampled losses retired because their service run ended or expired; not successful recoveries.", recoveryKind)
}

func (m *Metrics) ObserveServiceConnectivityRecovery(redundancy bool, elapsed time.Duration) {
	if m == nil || elapsed < 0 {
		return
	}
	kind := "connectivity"
	if redundancy {
		kind = "redundancy"
	}
	m.connectivityRecovery.With(recoveryKind.Dimension(kind)).Observe(elapsed.Seconds())
}

func (m *Metrics) ObserveServiceConnectivityEnded(redundancy bool) {
	if m == nil {
		return
	}
	kind := "connectivity"
	if redundancy {
		kind = "redundancy"
	}
	m.connectivityEnded.With(recoveryKind.Dimension(kind)).Inc()
}
