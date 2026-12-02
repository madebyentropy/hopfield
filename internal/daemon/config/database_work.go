package config

import (
	"errors"

	"github.com/madebyentropy/tnl/internal/failure"
)

// report whether new database work settings are present.
// the daemon uses this to preserve legacy offline inspection when absent.
func (c Config) DatabaseWorkConfigured() bool {
	return c.ExperimentalDatabaseWorkPools != "" && c.ExperimentalDatabaseWorkPools != "off" ||
		c.ExperimentalAuditReporting ||
		c.DatabasePublicationActive != 0 || c.DatabasePublicationOutstanding != 0 ||
		c.databaseClassLimitsConfigured()
}

func (c Config) databaseClassLimitsConfigured() bool {
	return c.DatabaseServingConnections != 0 || c.DatabaseServingOutstanding != 0 ||
		c.DatabaseReportingConnections != 0 || c.DatabaseReportingOutstanding != 0 ||
		c.DatabaseFinalizationConnections != 0 || c.DatabaseFinalizationOutstanding != 0
}

// check setting ownership and explicit opt-in. daemon
// composition delegates connection and capacity rules to the state owner.
func (c Config) ValidateDatabaseWork() error {
	invalid := func(message string) error {
		return failure.WrapSetting("configure database work", failure.ServerConfigInvalid,
			failure.SettingDatabaseWork, errors.New(message))
	}
	if c.DatabaseWorkConfigured() && !c.Role.RunsControl() {
		return invalid("database work settings are valid only for control and standalone")
	}
	if c.ExperimentalAuditReporting && c.ExperimentalDatabaseWorkPools != "shared" && c.ExperimentalDatabaseWorkPools != "reserved" {
		return invalid("experimental audit reporting requires shared or reserved database work pools")
	}
	switch c.ExperimentalDatabaseWorkPools {
	case "", "off":
		if c.databaseClassLimitsConfigured() {
			return invalid("database class limits require experimental-database-work-pools=shared or reserved")
		}
	case "shared", "reserved":
		if c.DatabasePublicationActive == 0 || c.DatabasePublicationOutstanding == 0 {
			return invalid("experimental database work pools require explicit publication active and outstanding limits")
		}
		if c.DatabaseServingConnections == 0 || c.DatabaseServingOutstanding == 0 ||
			c.DatabaseReportingConnections == 0 || c.DatabaseReportingOutstanding == 0 ||
			c.DatabaseFinalizationConnections == 0 || c.DatabaseFinalizationOutstanding == 0 {
			return invalid("experimental database work pools require explicit serving, reporting, and finalization limits")
		}
	default:
		return invalid("experimental-database-work-pools must be off, shared, or reserved")
	}
	return nil
}
