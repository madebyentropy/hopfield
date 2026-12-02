package state

import (
	"errors"
	"strings"
	"testing"
)

func TestPoolConfigValidationDoesNotOpenConnections(t *testing.T) {
	p := PoolConfig{
		URL:       "postgres://user:private-password@127.0.0.1:1/test?pool_max_conns=8",
		WorkPools: testWorkPoolConfig(),
	}
	if err := p.Validate(); err != nil {
		t.Fatal("offline pool validation tried the unreachable database", err)
	}
	p.URL += "&pool_max_conn_lifetime=private-invalid-duration"
	err := p.Validate()
	var invalid *PoolConfigError
	if !errors.As(err, &invalid) || errors.Unwrap(invalid) == nil ||
		strings.Contains(err.Error(), "private-password") || strings.Contains(err.Error(), "private-invalid-duration") {
		t.Fatal("pool validation lost its cause or exposed URL parameters", err)
	}
}
