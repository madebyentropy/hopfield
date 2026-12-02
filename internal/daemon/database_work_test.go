package daemon

import (
	"errors"
	"strings"
	"testing"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	daemonconfig "github.com/madebyentropy/tnl/internal/daemon/config"
	"github.com/madebyentropy/tnl/internal/failure"
)

func databaseWorkFixture() daemonconfig.Config {
	return daemonconfig.Config{
		Role: daemonconfig.RoleControl, DatabaseURL: "postgres://tnl:private-password@127.0.0.1:1/test?pool_max_conns=8",
		ExperimentalDatabaseWorkPools: "reserved",
		DatabasePublicationActive:     6, DatabasePublicationOutstanding: 512,
		DatabaseServingConnections: 2, DatabaseServingOutstanding: 512,
		DatabaseReportingConnections: 2, DatabaseReportingOutstanding: 512,
		DatabaseFinalizationConnections: 1, DatabaseFinalizationOutstanding: 512,
	}
}

func TestDatabaseWorkConfiguration(t *testing.T) {
	for _, role := range []daemonconfig.Role{daemonconfig.RoleControl, daemonconfig.RoleStandalone} {
		for _, mode := range []string{"shared", "reserved"} {
			t.Run(string(role)+"/"+mode, func(t *testing.T) {
				c := databaseWorkFixture()
				c.Role, c.ExperimentalDatabaseWorkPools = role, mode
				pool, err := DatabasePoolConfig(c)
				if err != nil || pool.WorkPools.ReserveConnections != (mode == "reserved") ||
					pool.WorkPools.Serving.Connections != 2 || pool.WorkPools.Reporting.Connections != 2 ||
					pool.WorkPools.Finalization.Connections != 1 || pool.PublicationAdmission.Active != 6 ||
					pool.PublicationAdmission.Outstanding != 512 || pool.URL != c.DatabaseURL {
					t.Fatal("database work configuration was lost or connected to the unreachable fixture", err)
				}
			})
		}
	}
	legacy := daemonconfig.Config{Role: daemonconfig.RoleControl, DatabaseURL: databaseWorkFixture().DatabaseURL}
	pool, err := DatabasePoolConfig(legacy)
	if err != nil || pool.WorkPools != (controlstate.WorkPoolConfig{}) || pool.PublicationAdmission != (controlstate.PublicationAdmissionConfig{}) {
		t.Fatal("omitted work settings changed legacy behavior", err)
	}
	legacy.DatabasePublicationActive, legacy.DatabasePublicationOutstanding = 6, 512
	pool, err = DatabasePoolConfig(legacy)
	if err != nil || pool.PublicationAdmission.Active != 6 || pool.WorkPools != (controlstate.WorkPoolConfig{}) {
		t.Fatal("independent publication admission required experimental physical pools", err)
	}
}

func TestDatabaseWorkConfigurationRejectsInvalidLimits(t *testing.T) {
	for name, change := range map[string]func(*daemonconfig.Config){
		"unknown mode":                    func(c *daemonconfig.Config) { c.ExperimentalDatabaseWorkPools = "automatic" },
		"limits without opt in":           func(c *daemonconfig.Config) { c.ExperimentalDatabaseWorkPools = "off" },
		"missing class":                   func(c *daemonconfig.Config) { c.DatabaseServingConnections, c.DatabaseServingOutstanding = 0, 0 },
		"missing publication limit":       func(c *daemonconfig.Config) { c.DatabasePublicationActive = 0 },
		"outstanding below writers":       func(c *daemonconfig.Config) { c.DatabaseReportingOutstanding = 1 },
		"no general connection":           func(c *daemonconfig.Config) { c.DatabaseServingConnections = 5 },
		"negative":                        func(c *daemonconfig.Config) { c.DatabaseFinalizationConnections = -1 },
		"unused role":                     func(c *daemonconfig.Config) { c.Role = daemonconfig.RoleRelay },
		"missing outstanding":             func(c *daemonconfig.Config) { c.DatabaseFinalizationOutstanding = 0 },
		"publication exceeds headroom":    func(c *daemonconfig.Config) { c.DatabasePublicationActive = 7 },
		"publication exceeds outstanding": func(c *daemonconfig.Config) { c.DatabasePublicationOutstanding = 5 },
		"shared without classes": func(c *daemonconfig.Config) {
			c.ExperimentalDatabaseWorkPools = "shared"
			c.DatabaseServingConnections, c.DatabaseServingOutstanding = 0, 0
			c.DatabaseReportingConnections, c.DatabaseReportingOutstanding = 0, 0
			c.DatabaseFinalizationConnections, c.DatabaseFinalizationOutstanding = 0, 0
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := databaseWorkFixture()
			change(&c)
			_, err := DatabasePoolConfig(c)
			typed, ok := failure.Of(err)
			if !ok || typed.Reason() != failure.ServerConfigInvalid || typed.Setting() != failure.SettingDatabaseWork ||
				errors.Unwrap(err) == nil {
				t.Fatal("invalid work configuration lost its classification", err)
			}
		})
	}
	c := databaseWorkFixture()
	c.DatabaseURL += "&pool_max_conn_lifetime=private-invalid-duration"
	_, err := DatabasePoolConfig(c)
	typed, ok := failure.Of(err)
	if !ok || typed.Reason() != failure.ServerDatabaseURLInvalid || typed.Setting() != failure.SettingDatabaseURL ||
		strings.Contains(err.Error(), "private-password") || strings.Contains(err.Error(), "private-invalid-duration") {
		t.Fatal("pool parameter rejection lost classification or exposed connection values", err)
	}
}
