package observability

import (
	"strings"
	"testing"
	"time"
)

func TestServiceConnectivitySnapshotFreshnessAndZeroAreDistinct(t *testing.T) {
	m := New("control")
	defer m.Shutdown(t.Context())
	const metric = "tnl_control_service_runs_connectivity"
	if strings.Contains(metricsText(t, m), metric+"{") {
		t.Fatal("missing initial inventory became a zero count")
	}
	m.ReplaceServiceConnectivity(ServiceConnectivitySnapshot{ObservedAt: time.Now(), Redundant: 2, Degraded: 1})
	text := metricsText(t, m)
	for _, want := range []string{
		metric + `{tnl_connectivity="redundant"} 2`,
		metric + `{tnl_connectivity="degraded"} 1`,
		metric + `{tnl_connectivity="disconnected"} 0`,
		`tnl_control_service_connectivity_recoveries_pending{tnl_recovery_kind="connectivity"} 0`,
	} {
		if !strings.Contains(text, want) {
			t.Fatal("missing complete inventory point", want)
		}
	}
	m.ReplaceServiceConnectivity(ServiceConnectivitySnapshot{ObservedAt: time.Now().Add(-2 * ServiceConnectivityFreshness), Redundant: 2})
	if !strings.Contains(metricsText(t, m), metric+`{tnl_connectivity="degraded"} 1`) {
		t.Fatal("an older concurrent publication replaced the newest snapshot")
	}
	stale := New("control")
	defer stale.Shutdown(t.Context())
	stale.ReplaceServiceConnectivity(ServiceConnectivitySnapshot{ObservedAt: time.Now().Add(-2 * ServiceConnectivityFreshness), Redundant: 2})
	if strings.Contains(metricsText(t, stale), metric+"{") {
		t.Fatal("stale connectivity inventory remained healthy")
	}
}

func TestServiceConnectivityAndConnectorMetricsHaveOnlyBoundedDimensions(t *testing.T) {
	names := map[string]bool{
		"tnl_control_service_runs_connectivity":                          true,
		"tnl_control_service_connectivity_recoveries_pending":            true,
		"tnl_control_service_connectivity_oldest_loss_timestamp_seconds": true,
		"tnl_control_service_connectivity_observed_timestamp_seconds":    true,
		"tnl_control_service_connectivity_recovery_duration_seconds":     true,
		"tnl_control_service_connectivity_recoveries_ended_total":        true,
		"tnl_relay_connector_operation_duration_seconds":                 true,
		"tnl_relay_connector_operations_total":                           true,
		"tnl_relay_connector_sessions":                                   true,
		"tnl_relay_connector_session_reservations":                       true,
		"tnl_relay_connector_packet_io_total":                            true,
		"tnl_relay_connector_packet_bytes_total":                         true,
	}
	for _, definition := range SharedVocabulary().Instruments {
		if !names[definition.Name] {
			continue
		}
		delete(names, definition.Name)
		for _, key := range definition.Dimensions {
			switch key {
			case connectivityState.Key(), recoveryKind.Key(), connectorOperation.Key(), OutcomeKey.Key(), Reason.Key(), State.Key(), Direction.Key(), MetricOverflow.Key():
			default:
				t.Fatal("new infrastructure metric acquired an identity dimension", definition.Name, key)
			}
		}
	}
	if len(names) != 0 {
		t.Fatal("missing declared infrastructure instruments", names)
	}
}
