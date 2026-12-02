package daemon

import (
	"context"
	"testing"
	"time"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	daemonconfig "github.com/madebyentropy/tnl/internal/daemon/config"
	"github.com/madebyentropy/tnl/internal/naming"
	"github.com/madebyentropy/tnl/internal/testutil"
)

func TestIntegrationConfiguredDatabaseWorkPools(t *testing.T) {
	testutil.RequireTestTier(t, testutil.TestTierIntegration)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	address := testutil.NewDisposablePostgresDatabaseURL(t, "configured_work")
	if err := controlstate.Migrate(ctx, address); err != nil {
		t.Fatal(err)
	}
	for _, role := range []daemonconfig.Role{daemonconfig.RoleControl, daemonconfig.RoleStandalone} {
		for _, mode := range []string{"shared", "reserved"} {
			t.Run(string(role)+"/"+mode, func(t *testing.T) {
				cfg := daemonconfig.Config{
					Role: role, DatabaseURL: address, StorageKey: testStorageKey, ManagedURLMode: naming.ManagedURLModeGenerated,
					ExperimentalDatabaseWorkPools: mode, DatabasePublicationActive: 6, DatabasePublicationOutstanding: 512,
					DatabaseServingConnections: 2, DatabaseServingOutstanding: 512,
					DatabaseReportingConnections: 2, DatabaseReportingOutstanding: 512,
					DatabaseFinalizationConnections: 1, DatabaseFinalizationOutstanding: 512,
				}
				database, err := openControlState(ctx, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer database.Close()
				pools := database.WorkPoolStats()
				wantPools := 1
				if mode == "reserved" {
					wantPools = 4
				}
				var maximum int32
				for _, pool := range pools {
					maximum += pool.MaxConns()
				}
				if len(pools) != wantPools || maximum != 8 {
					t.Fatal("daemon dropped or multiplied the configured work capacity", len(pools), maximum)
				}
				if err := database.Readiness(ctx); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
