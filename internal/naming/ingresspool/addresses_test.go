package pool

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestParseAddressesUsesCanonicalSets(t *testing.T) {
	ipv4 := []string{"192.0.2.11", "192.0.2.10"}
	ipv6 := []string{"2001:db8::11", "2001:db8::10"}
	v4, v6, err := ParseAddresses(ipv4, ipv6)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(AddressStrings(v4), []string{ipv4[1], ipv4[0]}) ||
		!slices.Equal(AddressStrings(v6), []string{ipv6[1], ipv6[0]}) {
		t.Fatal("address set was not sorted", v4, v6)
	}
	if ipv4[0] != "192.0.2.11" || ipv6[0] != "2001:db8::11" {
		t.Fatal("parsing mutated caller addresses")
	}
	for _, family := range []int{4, 6} {
		var values []string
		for i := range MaxAddressesPerFamily {
			if family == 4 {
				values = append(values, fmt.Sprintf("192.0.2.%d", i+1))
			} else {
				values = append(values, fmt.Sprintf("2001:db8::%x", i+1))
			}
		}
		v4, v6 := values, []string(nil)
		if family == 6 {
			v4, v6 = nil, values
		}
		if _, _, err := ParseAddresses(v4, v6); err != nil {
			t.Fatal("valid maximum address set rejected", err)
		}
	}
}

func TestParseAddressesRejectsInvalidWithoutUnsafeOutput(t *testing.T) {
	for _, test := range []struct {
		name       string
		ipv4, ipv6 []string
	}{
		{name: "empty"},
		{name: "wrong IPv4 family", ipv4: []string{"2001:db8::1"}},
		{name: "wrong IPv6 family", ipv6: []string{"192.0.2.1"}},
		{name: "mapped IPv4", ipv6: []string{"::ffff:192.0.2.1"}},
		{name: "scoped", ipv6: []string{"fe80::1%en0"}},
		{name: "noncanonical", ipv6: []string{"2001:0db8::1"}},
		{name: "network", ipv4: []string{"192.0.2.1/32"}},
		{name: "duplicate IPv4", ipv4: []string{"192.0.2.1", "192.0.2.1"}},
		{name: "duplicate IPv6", ipv6: []string{"2001:db8::1", "2001:db8::1"}},
		{name: "too many", ipv4: make([]string, MaxAddressesPerFamily+1)},
		{name: "unsafe input", ipv4: []string{"secret\naddress"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			v4, v6, err := ParseAddresses(test.ipv4, test.ipv6)
			var invalid *AddressError
			if !errors.As(err, &invalid) || invalid.Code != "ingress.addresses_invalid" || v4 != nil || v6 != nil {
				t.Fatal("invalid set lost its classification", v4, v6, err)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "\n") {
				t.Fatal("unsafe input reached the authored message")
			}
			if test.name == "unsafe input" && errors.Unwrap(invalid) == nil {
				t.Fatal("address parser cause was discarded")
			}
		})
	}
}
