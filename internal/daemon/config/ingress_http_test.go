package config

import (
	"testing"

	"github.com/madebyentropy/tnl/internal/failure"
)

func TestIngressHTTPIsOptInAndUsesAnIndependentCapacity(t *testing.T) {
	args := []string{
		"--role", "ingress", "--control-hostname", "control.example.test",
		"--ingress-control-credential", testClusterSecret, "--forwarding-credential", testForwarding,
		"--ingress-id", "ingress-test",
	}
	disabled, err := Parse(args)
	if err != nil {
		t.Fatal(err)
	}
	if disabled.IngressHTTPListen != "" {
		t.Fatal("HTTP redirect enabled without configuration")
	}
	enabled, err := Parse(append(args, "--ingress-http-listen", ":80", "--ingress-http-connection-limit", "7"))
	if err != nil {
		t.Fatal(err)
	}
	if enabled.IngressHTTPConnectionLimit != 7 || enabled.IngressHTTPListen != ":80" {
		t.Fatal("HTTP redirect configuration was lost")
	}
	for _, option := range []string{"ingress_http_listen", "ingress_http_connection_limit"} {
		for _, role := range []Role{RoleControl, RoleRelay} {
			if SettingApplies(option, role) {
				t.Fatal("redirect setting applies to a non-ingress role")
			}
		}
	}
}

func TestIngressHTTPRejectsInvalidListenAndCapacity(t *testing.T) {
	args := []string{
		"--role", "ingress", "--control-hostname", "control.example.test",
		"--ingress-control-credential", testClusterSecret, "--forwarding-credential", testForwarding,
		"--ingress-id", "ingress-test",
	}
	for _, item := range []struct {
		address, capacity string
		reason            failure.Reason
	}{
		{"private-input", "7", failure.ServerListenAddressInvalid},
		{":80", "0", failure.ServerConfigInvalid},
		{":80", "-2", failure.ServerConfigInvalid},
	} {
		_, err := Parse(append(args, "--ingress-http-listen", item.address, "--ingress-http-connection-limit", item.capacity))
		reason, definition, ok := failure.Describe(err)
		if !ok || reason != item.reason || definition.Class != failure.Invalid || definition.Retry != failure.RetryAfterChange {
			t.Fatalf("invalid redirect settings = %s %+v", reason, definition)
		}
	}
}
