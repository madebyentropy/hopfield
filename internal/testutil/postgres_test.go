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

func TestPooledPostgresDatabaseRoleURLKeepsExplicitRuntimeRole(t *testing.T) {
	got := pooledPostgresDatabaseRoleURL(t,
		"postgres://tenant_runtime:private%3A%40%2Fsecret@127.0.0.1:5432/tnl_disposable?sslmode=disable&application_name=direct",
		"postgres://owner:pooled@127.0.0.1:6432/postgres?sslmode=require&pool_max_conns=8")
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	password, found := parsed.User.Password()
	if parsed.Host != "127.0.0.1:6432" || parsed.Path != "/tnl_disposable" ||
		parsed.User.Username() != "tenant_runtime" || !found || password != "private:@/secret" ||
		parsed.Query().Get("sslmode") != "require" || parsed.Query().Get("pool_max_conns") != "8" ||
		parsed.Query().Has("application_name") {
		t.Fatal("role-preserving pooler URL lost explicit authority or pooler settings")
	}
}
