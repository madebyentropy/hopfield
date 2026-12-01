package relay

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/transport/tunnel"
	"github.com/madebyentropy/tnl/pkg/protocol/tunnelv1"
)

func connectorMetricValue(t *testing.T, metrics *observability.Metrics, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := metrics.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.Metric {
			actual := make(map[string]string)
			for _, label := range metric.Label {
				actual[label.GetName()] = label.GetValue()
			}
			matches := true
			for key, value := range labels {
				matches = matches && actual[key] == value
			}
			if matches {
				return metric.GetCounter().GetValue() + metric.GetGauge().GetValue() + float64(metric.GetHistogram().GetSampleCount())
			}
		}
	}
	t.Fatal("missing connector metric", name, labels)
	return 0
}

func TestConnectorAdmissionMetricsRetainScopeAndIdempotentRelease(t *testing.T) {
	f := newConnectorBindingFixture(t)
	metrics := observability.New("relay")
	defer metrics.Shutdown(t.Context())
	f.acceptor.Observer = metrics
	var releases []func()
	reserve := func(proof tunnelv1.ConnectorPairLegProof) {
		t.Helper()
		release, err := f.acceptor.reserve(proof)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	rejected := func(proof tunnelv1.ConnectorPairLegProof, resource string) {
		t.Helper()
		_, err := f.acceptor.reserve(proof)
		var protocol *tunnel.ProtocolError
		if !errors.As(err, &protocol) || protocol.Code != tunnelv1.CapacityExceeded {
			t.Fatal("instrumentation changed capacity rejection", err)
		}
		if got := connectorMetricValue(t, metrics, "tnl_admission_rejections_total", map[string]string{"tnl_capacity_resource": resource}); got != 1 {
			t.Fatal("capacity rejection lost its scope", resource, got)
		}
	}
	for range ConnectorLegSessionCapacity {
		reserve(f.proof)
	}
	rejected(f.proof, "connector_leg_sessions")
	for index := ConnectorLegSessionCapacity; index < ConnectorRunSessionCapacity; index++ {
		proof := f.proof
		proof.PairID = fmt.Sprintf("private-pair-%d", index)
		reserve(proof)
	}
	proof := f.proof
	proof.PairID = "another-private-pair"
	rejected(proof, "connector_run_sessions")
	for index := ConnectorRunSessionCapacity; index < ConnectorSessionCapacity; index++ {
		proof := f.proof
		proof.ServiceRunID = fmt.Sprintf("private-run-%d", index)
		proof.PairID = fmt.Sprintf("private-pair-%d", index)
		reserve(proof)
	}
	proof.ServiceRunID = "independent-private-run"
	rejected(proof, "connector_sessions")
	if got := connectorMetricValue(t, metrics, "tnl_relay_connector_session_reservations", nil); got != ConnectorSessionCapacity {
		t.Fatal("reservations omitted candidates", got)
	}
	for _, release := range releases {
		release()
		release()
	}
	if got := connectorMetricValue(t, metrics, "tnl_relay_connector_session_reservations", nil); got != 0 {
		t.Fatal("release was missing or counted twice", got)
	}
}

func TestConnectorClaimAndSessionMetricsPreserveRejection(t *testing.T) {
	f := newConnectorBindingFixture(t)
	metrics := observability.New("relay")
	defer metrics.Shutdown(t.Context())
	f.acceptor.Observer = metrics
	delivery, outer := f.candidate(t, 1, "127.0.0.1:58001")
	err := f.acceptor.serve(t.Context(), outer, nil, delivery.proof, delivery.claim)
	var protocol *tunnel.ProtocolError
	if !errors.As(err, &protocol) || protocol.Code != tunnelv1.Unauthenticated {
		t.Fatal("instrumentation hid invalid control-session rejection", err)
	}
	for _, check := range []struct {
		name, operation, outcome string
		want                     float64
	}{
		{"tnl_relay_connector_operations_total", "claim", "success", 1},
		{"tnl_relay_connector_operations_total", "session", "denied", 1},
	} {
		if got := connectorMetricValue(t, metrics, check.name, map[string]string{"tnl_connector_operation": check.operation, "tnl_outcome": check.outcome}); got != check.want {
			t.Fatal("operation was missing or duplicated", check.operation, got)
		}
	}
	if got := connectorMetricValue(t, metrics, "tnl_relay_connector_sessions", map[string]string{"tnl_state": "active"}); got != 0 {
		t.Fatal("failed session leaked its active gauge", got)
	}
}

func TestConnectorCarrierMetricsCountOnlyAdmittedPacketBytes(t *testing.T) {
	metrics := observability.New("relay")
	defer metrics.Shutdown(t.Context())
	frame := connectorBindingFrame(t, tunnelv1.PeerProbe)
	physical := &connectorMetricsCarrier{connectorSourceTestCarrier: &connectorSourceTestCarrier{}, frame: frame}
	carrier := newConnectorBindingCarrier(physical, nil, connectorProbe, func() {})
	carrier.observer = metrics
	if _, err := carrier.Receive(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := carrier.Send(t.Context(), frame); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("private target, service and payload must never become labels")
	physical.send = func(context.Context) error { return failure }
	if err := carrier.Send(t.Context(), frame); !errors.Is(err, failure) {
		t.Fatal("send observation changed the carrier error", err)
	}
	physical.receiveErr = failure
	if _, err := carrier.Receive(t.Context()); !errors.Is(err, failure) {
		t.Fatal("receive observation changed the carrier error", err)
	}
	for _, direction := range []string{"visitor_to_publisher", "publisher_to_visitor"} {
		if got := connectorMetricValue(t, metrics, "tnl_relay_connector_packet_bytes_total", map[string]string{"tnl_direction": direction}); got != float64(len(frame)) {
			t.Fatal("failed packet I/O counted bytes", direction, got)
		}
		if got := connectorMetricValue(t, metrics, "tnl_relay_connector_packet_io_total", map[string]string{"tnl_direction": direction, "tnl_outcome": "error"}); got != 1 {
			t.Fatal("packet failure was lost", direction, got)
		}
	}
	families, err := metrics.Gather()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprint(families), failure.Error()) {
		t.Fatal("packet error text became metric data")
	}
}

type connectorMetricsCarrier struct {
	*connectorSourceTestCarrier
	frame      []byte
	receiveErr error
}

func (c *connectorMetricsCarrier) Receive(context.Context) ([]byte, error) {
	return c.frame, c.receiveErr
}
