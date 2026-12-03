package daemon

import (
	"errors"
	"slices"
	"testing"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/testutil"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

func TestIntegrationStartupIngressConfigRejectsReservedPorts(t *testing.T) {
	testutil.RequireTestTier(t, testutil.TestTierIntegration)
	f := newServiceRuntimeFixture(t, false, nil)
	protocol := controlv1.Tcp
	service, err := f.identity.routes.CreateService(t.Context(), f.identity.teamID, "reserved", "reserved",
		controlv1.ServiceMetadata{Protocol: protocol},
		&controlv1.ProjectServiceConfiguration{Protocol: &protocol, Public: new(true), Target: "localhost:3000"})
	if err != nil || service.Endpoint == nil || service.Endpoint.Port == 0 {
		t.Fatal("fixture did not reserve a public port", service.Endpoint, err)
	}
	before, err := f.database.GetIngressPool(t.Context(), controlstate.PrimaryIngressPoolID)
	if err != nil {
		t.Fatal(err)
	}
	cfg := f.controlConfig
	cfg.IngressIPv4Addresses = []string{"192.0.2.20"}
	cfg.ServicePortRanges = nil
	err = configureIngressPool(t.Context(), f.database, cfg)
	typed, ok := failure.Of(err)
	if !ok || typed.Reason() != failure.ServerConfigInvalid || !errors.Is(err, controlstate.ErrServicePortsInUse) {
		t.Fatal("startup lost the reserved-port failure or its cause", err)
	}
	definition, ok := failure.DefinitionFor(typed.Reason())
	if !ok || definition.Retry != failure.RetryAfterChange {
		t.Fatal("reserved-port removal can retry without fixing configuration", definition)
	}
	after, err := f.database.GetIngressPool(t.Context(), controlstate.PrimaryIngressPoolID)
	if err != nil || before.State != after.State || !slices.Equal(before.IPv4Addresses, after.IPv4Addresses) ||
		!slices.Equal(before.IPv6Addresses, after.IPv6Addresses) {
		t.Fatal("rejected startup changed saved ingress addresses", before, after, err)
	}
}
