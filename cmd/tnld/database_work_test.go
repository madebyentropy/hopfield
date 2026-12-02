package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/madebyentropy/tnl/internal/daemon"
	daemonconfig "github.com/madebyentropy/tnl/internal/daemon/config"
	"github.com/madebyentropy/tnl/internal/failure"
)

func databaseWorkConfigFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tnl.yml")
	if err := os.WriteFile(path, []byte(`version: 1
tnld:
  role: standalone
  database_url: postgres://tnl:private-password@127.0.0.1:1/test?pool_max_conns=16
  server_domain: tnl.example.com
  control_proxy_provider: single-xff
  managed_domain: tunnels.example.com
  route53_server_zone_id: ZSERVER
  acme_email: operator@example.com
  acme_accept_terms: true
  oidc_issuer: https://identity.example.test
  oidc_client_id: server
  storage_key: AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA
  experimental_database_work_pools: reserved
  database_publication_active: 6
  database_publication_outstanding: 512
  database_serving_connections: 2
  database_serving_outstanding: 512
  database_reporting_connections: 2
  database_reporting_outstanding: 512
  database_finalization_connections: 1
  database_finalization_outstanding: 512
`), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDatabaseWorkConfigFileEnvironmentAndFlag(t *testing.T) {
	path := databaseWorkConfigFile(t)
	for _, test := range []struct {
		name, environment, flag string
		want                    int32
	}{
		{"file", "", "", 2}, {"environment", "3", "", 3}, {"flag", "3", "1", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.environment != "" {
				t.Setenv("TNLD_DATABASE_REPORTING_CONNECTIONS", test.environment)
			}
			args := []string{"serve", "--config", path}
			if test.flag != "" {
				args = append(args, "--database-reporting-connections", test.flag)
			}
			var flags tnldCLI
			parser := parseServerForTest(&flags, new(bytes.Buffer))
			parsed, err := parser(args)
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := resolveServeCommand(path, daemonconfig.Config(flags.Serve.Values), parsed)
			if err != nil {
				t.Fatal(err)
			}
			pool, err := daemon.DatabasePoolConfig(resolved)
			if err != nil || pool.WorkPools.Reporting.Connections != test.want || !pool.WorkPools.ReserveConnections {
				t.Fatal("file, environment, or flag lost database work configuration", err)
			}
		})
	}
	var output bytes.Buffer
	if err := run(t.Context(), []string{"config", "check", "--config", path}, &output); err != nil || output.Len() != 0 {
		t.Fatal("offline work-pool check connected or emitted output", err)
	}
	if err := run(t.Context(), []string{"config", "show", "--config", path}, &output); err != nil {
		t.Fatal(err)
	}
	var settings map[string]daemonconfig.SettingValue
	if err := json.Unmarshal(output.Bytes(), &settings); err != nil {
		t.Fatal(err)
	}
	if settings["experimental_database_work_pools"].Value != "reserved" ||
		settings["experimental_database_work_pools"].Source != "file" || settings["database_url"].Value != "[redacted]" {
		t.Fatal("offline work-pool inspection lost its mode, source, or credential redaction")
	}
}

func TestDatabaseWorkConfigCheckRejectsUnsafePoolParameters(t *testing.T) {
	path := databaseWorkConfigFile(t)
	t.Setenv("TNLD_DATABASE_URL", "postgres://tnl:private-password@127.0.0.1:1/test?pool_max_conns=private-invalid-count")
	var output bytes.Buffer
	err := run(t.Context(), []string{"config", "check", "--config", path}, &output)
	typed, ok := failure.Of(err)
	if !ok || typed.Reason() != failure.ServerDatabaseURLInvalid || typed.Setting() != failure.SettingDatabaseURL {
		t.Fatal("offline pool validation lost its diagnostic classification", err)
	}
	if output.Len() != 0 {
		t.Fatal("rejected configuration wrote a successful result")
	}
	writeTerminalError(&output, err)
	for _, private := range []string{"private-password", "private-invalid-count", "postgres://"} {
		if strings.Contains(output.String(), private) {
			t.Fatal("offline pool validation exposed a configured URL value")
		}
	}
}
