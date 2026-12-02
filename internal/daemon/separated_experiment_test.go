package daemon

import (
	"errors"
	"flag"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/benchworkload"
	"github.com/madebyentropy/tnl/internal/ingress"
	"github.com/madebyentropy/tnl/internal/transport/muxsession"
	"github.com/madebyentropy/tnl/internal/transport/tunnel"
)

var (
	runtimeLoadIngressProcs        = flag.Int("tnl-runtime-load-ingress-procs", 0, "ingress Go workers; zero retains runtime default")
	runtimeLoadRelayProcs          = flag.Int("tnl-runtime-load-relay-procs", 0, "relay Go workers; zero retains runtime default")
	runtimeLoadForwardingTransport = flag.String("tnl-runtime-load-forwarding-transport", "auto", "auto, quic, or wss internal forwarding")
	runtimeLoadPublisherTransport  = flag.String("tnl-runtime-load-publisher-transport", "mixed", "mixed, quic, or tcp publisher transport")
	runtimeLoadHeldInterval        = flag.Duration("tnl-runtime-load-held-interval", 100*time.Millisecond, "held tick cadence; zero keeps connections idle after their opening tick")
	runtimeLoadResponseBytes       = flag.Int("tnl-runtime-load-response-bytes", 32768, "fresh HTTP response payload bytes")
	runtimeLoadReuse               = flag.Bool("tnl-runtime-load-reuse", false, "reuse visitor HTTP connections at the same request rate")
)

type separatedExperiment struct {
	IngressProcs        int           `json:"ingress_procs"`
	RelayProcs          int           `json:"relay_procs"`
	ForwardingTransport string        `json:"forwarding_transport"`
	PublisherTransport  string        `json:"publisher_transport"`
	HeldInterval        time.Duration `json:"held_interval_ns"`
	ResponseBytes       int           `json:"response_bytes"`
	Reuse               bool          `json:"reuse"`
}

func selectedSeparatedExperiment() separatedExperiment {
	return separatedExperiment{*runtimeLoadIngressProcs, *runtimeLoadRelayProcs,
		*runtimeLoadForwardingTransport, *runtimeLoadPublisherTransport,
		*runtimeLoadHeldInterval, *runtimeLoadResponseBytes, *runtimeLoadReuse}
}

func (e separatedExperiment) validate(capacityOnly bool, workload string) error {
	if e.IngressProcs < 0 || e.IngressProcs > 16 || e.RelayProcs < 0 || e.RelayProcs > 16 ||
		!slices.Contains([]string{"auto", "quic", "wss"}, e.ForwardingTransport) ||
		!slices.Contains([]string{"mixed", "quic", "tcp"}, e.PublisherTransport) ||
		e.HeldInterval < 0 || e.HeldInterval > time.Minute ||
		e.ResponseBytes < 1 || e.ResponseBytes > 1<<20 {
		return errors.New("invalid controlled runtime experiment settings")
	}
	if !capacityOnly && (e.HeldInterval != 100*time.Millisecond || e.Reuse) {
		return errors.New("idle/changed-cadence and reused-connection experiments require capacity-only mode")
	}
	if workload != "public-url" && (e.HeldInterval != 100*time.Millisecond || e.Reuse || e.ResponseBytes != 32768 || e.PublisherTransport != "mixed") {
		return errors.New("HTTP traffic and publisher transport controls require the public-url workload")
	}
	return nil
}

func validateSeparatedExperiment(t *testing.T) {
	t.Helper()
	if err := selectedSeparatedExperiment().validate(*runtimeLoadCapacityOnly, *runtimeLoadWorkload); err != nil {
		t.Fatal(err)
	}
}

func applySeparatedProcs(component string, plan map[string][]string) {
	procs := 0
	if slices.Contains(plan["ingresses"], component) {
		procs = *runtimeLoadIngressProcs
	} else if slices.Contains(plan["relays"], component) {
		procs = *runtimeLoadRelayProcs
	}
	if procs > 0 {
		runtime.GOMAXPROCS(procs)
	}
}

func recordSeparatedExperiment(t *testing.T) {
	separatedResult(t, "experiment", selectedSeparatedExperiment())
}

func separatedForwarderOptions(t *testing.T, component string) func(*ingress.ForwarderConfig) {
	var mu sync.Mutex
	counts := map[string]int{}
	return func(config *ingress.ForwarderConfig) {
		if *runtimeLoadForwardingTransport == "wss" {
			config.QUIC = muxsession.DisabledConnector{}
		}
		config.DisableWebSocket = *runtimeLoadForwardingTransport == "quic"
		config.OnTransportSelected = func(_, _ string, selected tunnel.Transport) {
			mu.Lock()
			defer mu.Unlock()
			counts[string(selected)]++
			separatedResult(t, component+"-forwarding-transports", counts)
			if *runtimeLoadForwardingTransport != "auto" && string(selected) != *runtimeLoadForwardingTransport {
				t.Errorf("unexpected forwarding transport %s", selected)
			}
		}
	}
}

func recordSeparatedPublisherTransport(t *testing.T, index int, observation benchworkload.TransportObservation) {
	separatedResult(t, *separatedComponent+"-publisher-"+strconv.Itoa(index)+"-slot-"+strconv.Itoa(int(observation.Slot))+"-transport", observation)
}

func TestSeparatedExperimentBoundsAndFaultWorkloads(t *testing.T) {
	baseline := separatedExperiment{ForwardingTransport: "auto", PublisherTransport: "mixed", HeldInterval: 100 * time.Millisecond, ResponseBytes: 32768}
	for _, mutate := range []func(*separatedExperiment){
		func(e *separatedExperiment) { e.IngressProcs = -1 },
		func(e *separatedExperiment) { e.RelayProcs = 17 },
		func(e *separatedExperiment) { e.ForwardingTransport = "tcp" },
		func(e *separatedExperiment) { e.PublisherTransport = "wss" },
		func(e *separatedExperiment) { e.HeldInterval = -1 },
		func(e *separatedExperiment) { e.HeldInterval = time.Minute + 1 },
		func(e *separatedExperiment) { e.ResponseBytes = 0 },
		func(e *separatedExperiment) { e.ResponseBytes = 1<<20 + 1 },
	} {
		e := baseline
		mutate(&e)
		if err := e.validate(true, "public-url"); err == nil {
			t.Fatalf("accepted invalid experiment %+v", e)
		}
	}
	for _, interval := range []time.Duration{0, time.Second, 100 * time.Millisecond} {
		for _, reuse := range []bool{false, true} {
			e := baseline
			e.HeldInterval, e.Reuse = interval, reuse
			for _, capacityOnly := range []bool{false, true} {
				wantValid := capacityOnly || interval == baseline.HeldInterval && !reuse
				if err := e.validate(capacityOnly, "public-url"); (err == nil) != wantValid {
					t.Fatalf("capacity=%t experiment=%+v error=%v", capacityOnly, e, err)
				}
			}
			if err := e.validate(true, "connect"); (err == nil) != (interval == baseline.HeldInterval && !reuse) {
				t.Fatalf("ignored HTTP controls for connector workload: %+v %v", e, err)
			}
		}
	}
}

func TestSeparatedExperimentTransportControls(t *testing.T) {
	for _, forwarding := range []string{"auto", "quic", "wss"} {
		for _, publisher := range []string{"mixed", "quic", "tcp"} {
			t.Run(fmt.Sprintf("%s-%s", forwarding, publisher), func(t *testing.T) {
				e := separatedExperiment{IngressProcs: 1, RelayProcs: 16, ForwardingTransport: forwarding, PublisherTransport: publisher, ResponseBytes: 1}
				if err := e.validate(true, "public-url"); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
