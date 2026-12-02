package daemon

import (
	"errors"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	daemonconfig "github.com/madebyentropy/tnl/internal/daemon/config"
	"github.com/madebyentropy/tnl/internal/failure"
)

// resolve explicit settings and the process's database plan
// without starting listeners, workers, or database connections.
func ResolveConfig(c daemonconfig.Config, supplied map[string]bool) (daemonconfig.Config, error) {
	resolved, err := daemonconfig.ResolveExplicit(c, supplied)
	if err != nil {
		return daemonconfig.Config{}, err
	}
	if resolved.Role.RunsControl() {
		if _, err := DatabasePoolConfig(resolved); err != nil {
			return daemonconfig.Config{}, err
		}
	}
	return resolved, nil
}

// plan control's pool for startup and offline inspection.
// configuration owns opt-in and setting sources; state owns capacity validation.
// this operation never opens a database or changes the configured URL.
func DatabasePoolConfig(c daemonconfig.Config) (controlstate.PoolConfig, error) {
	if err := c.ValidateDatabaseWork(); err != nil {
		return controlstate.PoolConfig{}, err
	}
	pool := controlstate.PoolConfig{
		URL: c.DatabaseURL, DisablePreparedStatements: c.DisablePreparedStatements,
		PublicationAdmission: controlstate.PublicationAdmissionConfig{
			Active: c.DatabasePublicationActive, Outstanding: c.DatabasePublicationOutstanding,
		},
	}
	if c.ExperimentalDatabaseWorkPools == "shared" || c.ExperimentalDatabaseWorkPools == "reserved" {
		pool.WorkPools = controlstate.WorkPoolConfig{
			Serving:            controlstate.WorkPoolLimit{Connections: c.DatabaseServingConnections, Outstanding: c.DatabaseServingOutstanding},
			Reporting:          controlstate.WorkPoolLimit{Connections: c.DatabaseReportingConnections, Outstanding: c.DatabaseReportingOutstanding},
			Finalization:       controlstate.WorkPoolLimit{Connections: c.DatabaseFinalizationConnections, Outstanding: c.DatabaseFinalizationOutstanding},
			ReserveConnections: c.ExperimentalDatabaseWorkPools == "reserved",
		}
	}
	if c.DatabaseWorkConfigured() {
		if err := pool.Validate(); err != nil {
			var urlError *controlstate.PoolConfigError
			if errors.As(err, &urlError) {
				return controlstate.PoolConfig{}, failure.WrapSetting("validate database pool parameters",
					failure.ServerDatabaseURLInvalid, failure.SettingDatabaseURL, err)
			}
			return controlstate.PoolConfig{}, failure.WrapSetting("configure database work", failure.ServerConfigInvalid,
				failure.SettingDatabaseWork, err)
		}
	}
	return pool, nil
}
