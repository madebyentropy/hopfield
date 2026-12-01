package observability

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/failure"
)

func TestRelayConnectorMetricsCountInfrastructureNotApplications(t *testing.T) {
	m := New("relay")
	defer m.Shutdown(t.Context())
	m.RegisterRelayConnectorCapacity(64, 8, 2)
	m.RegisterRelayConnectorCapacity(64, 8, 2)
	m.AddRelayConnectorReservations(2)
	m.AddRelayConnectorReservations(-1)
	m.AddRelayConnectorSessions(false, 1)
	m.AddRelayConnectorSessions(false, -1)
	m.AddRelayConnectorSessions(true, 1)
	m.ObserveRelayConnectorOperation(ConnectorDeliveryClaim, nil, 10*time.Millisecond)
	m.ObserveRelayConnectorOperation(ConnectorDeliveryRenew, context.DeadlineExceeded, time.Second)
	m.ObserveRelayConnectorOperation(ConnectorDeliveryOperation(255), nil, time.Second)
	m.ObserveRelayConnectorCapacityRejection("process")
	m.ObserveRelayConnectorCapacityRejection("private-service-id")
	m.ObserveRelayConnectorPacket(false, 100, nil)
	m.ObserveRelayConnectorPacket(true, 80, nil)
	m.ObserveRelayConnectorPacket(true, 80, context.DeadlineExceeded)
	text := metricsText(t, m)
	for _, want := range []string{
		`tnl_relay_connector_session_reservations 1`,
		`tnl_admission_limit{tnl_capacity_resource="connector_sessions"} 128`,
		`tnl_relay_connector_sessions{tnl_state="pending"} 0`,
		`tnl_relay_connector_sessions{tnl_state="active"} 1`,
		`tnl_relay_connector_packet_bytes_total{tnl_direction="visitor_to_publisher"} 100`,
		`tnl_relay_connector_packet_bytes_total{tnl_direction="publisher_to_visitor"} 80`,
		`tnl_relay_connector_operation_duration_seconds_count{tnl_connector_operation="claim",tnl_outcome="success"} 1`,
		`tnl_relay_connector_operation_duration_seconds_count{tnl_connector_operation="renew",tnl_outcome="timeout"} 1`,
		`tnl_admission_rejections_total{tnl_capacity_resource="connector_sessions"} 1`,
	} {
		if !strings.Contains(text, want) {
			t.Fatal("connector observation missing or double counted", want)
		}
	}
}

func TestConnectorDeliveryMetricsDoNotHideIndependentFailuresBehindCancellation(t *testing.T) {
	operation := errors.New("private independent operation failure")
	denied := failure.Wrap("authorize connector", failure.ServerDenied, errors.New("private denial detail"))
	for _, test := range []struct {
		name string
		err  error
		want Outcome
	}{
		{"success", nil, Success},
		{"canceled", context.Canceled, Canceled},
		{"deadline", context.DeadlineExceeded, Timeout},
		{"independent failure", errors.Join(context.Canceled, operation), Error},
		{"deadline and independent failure", errors.Join(context.DeadlineExceeded, operation), Error},
		{"denied and canceled", errors.Join(context.Canceled, denied), Denied},
		{"denied and independent failure", errors.Join(denied, context.Canceled, operation), Error},
		{"wrapped joined failure", fmt.Errorf("private wrapper: %w", errors.Join(context.Canceled, operation)), Error},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := connectorDeliveryOutcome(test.err); got != test.want {
				t.Fatal("independent failure was hidden", got, test.want)
			}
		})
	}
}

func TestIngressOutcomeCountersIncludeIdleZeros(t *testing.T) {
	m := New("ingress")
	defer m.Shutdown(t.Context())
	text := metricsText(t, m)
	for _, outcome := range []string{"success", "error", "denied", "rejected"} {
		if !strings.Contains(text, `tnl_ingress_visitor_connections_total{tnl_outcome="`+outcome+`"} 0`) {
			t.Fatal("idle ingress outcome is indistinguishable from missing instrumentation", outcome)
		}
	}
}
