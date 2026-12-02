package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDatabaseWorkFlagsEnvironmentAndInspection(t *testing.T) {
	t.Setenv("TNLD_DATABASE_REPORTING_CONNECTIONS", "2")
	flags := []string{
		"--experimental-database-work-pools=reserved", "--database-publication-active=6", "--database-publication-outstanding=512",
		"--database-serving-connections=2", "--database-serving-outstanding=512",
		"--database-reporting-outstanding=512", "--database-finalization-connections=1", "--database-finalization-outstanding=512",
	}
	for _, role := range []Role{RoleControl, RoleStandalone} {
		c := validCertificateConfig(t, role, flags...)
		if c.DatabaseReportingConnections != 2 {
			t.Fatal("database reporting environment limit was ignored")
		}
		overridden := validCertificateConfig(t, role, append(flags, "--database-reporting-connections=1")...)
		if overridden.DatabaseReportingConnections != 1 {
			t.Fatal("database reporting flag did not override the environment")
		}
		values := Inspect(c, map[string]string{"experimental_database_work_pools": "flag", "database_serving_connections": "file"})
		if values["experimental_database_work_pools"].Value != "reserved" ||
			values["database_serving_connections"].Source != "file" || values["database_reporting_connections"].Source != "environment" {
			t.Fatal("database work inspection lost values or source precedence", values)
		}
		data, err := json.Marshal(values)
		if err != nil || strings.Contains(string(data), "postgres://") || strings.Contains(string(data), "secret@") {
			t.Fatal("database work inspection exposed connection credentials", err)
		}
	}
}

func TestExplicitDatabaseWorkRejectsUnusedRole(t *testing.T) {
	c := validCertificateConfig(t, RoleRelay)
	c.ExperimentalDatabaseWorkPools = "off"
	if _, err := ResolveExplicit(c, map[string]bool{"experimental_database_work_pools": true}); err == nil {
		t.Fatal("explicit default database work mode was accepted for a relay")
	}
	c.ExperimentalDatabaseWorkPools = "reserved"
	if err := c.Validate(); err == nil {
		t.Fatal("direct relay configuration ignored database work")
	}
}
