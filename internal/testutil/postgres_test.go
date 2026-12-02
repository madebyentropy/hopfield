package testutil

import (
	"net/url"
	"testing"
)

func TestPooledPostgresDatabaseURLKeepsDatabaseAndPoolerSettings(t *testing.T) {
	got := pooledPostgresDatabaseURL(t,
		"postgres://owner:direct@127.0.0.1:5432/tnl_disposable?sslmode=disable&application_name=direct",
		"postgres://runtime:pooled@127.0.0.1:6432/postgres?sslmode=require&pool_max_conns=8")
	parsed, err := url.Parse(got)
	if err != nil || parsed.Host != "127.0.0.1:6432" || parsed.Path != "/tnl_disposable" ||
		parsed.User.Username() != "runtime" || parsed.Query().Get("sslmode") != "require" ||
		parsed.Query().Get("pool_max_conns") != "8" || parsed.Query().Has("application_name") {
		t.Fatal("pooled URL lost the selected database or inherited direct connection settings")
	}
}
