package main

import (
	"strings"
	"testing"
)

func TestPostgresPoolerFixtureUsesPinnedSharedTransactionPool(t *testing.T) {
	if !strings.Contains(pgbouncerImage, "@sha256:") {
		t.Fatal("pooler fixture is not digest pinned")
	}
	for _, setting := range []string{
		"* = host=database port=5432", "pool_mode = transaction", "default_pool_size = 45",
		"reserve_pool_size = 0", "max_db_connections = 45", "max_client_conn = 256", "max_prepared_statements = 1024",
	} {
		if !strings.Contains(testPoolerConfig, setting+"\n") {
			t.Fatalf("pooler fixture lost %q", setting)
		}
	}
}
