package pool

import (
	"errors"
	"net/netip"
	"slices"
)

const MaxAddressesPerFamily = 16

type AddressError struct {
	Code  string
	cause error
}

func (e *AddressError) Error() string {
	return "configure at least one ingress IP address, with at most 16 distinct canonical addresses per family"
}

func (e *AddressError) Unwrap() error { return e.cause }

// ParseAddresses validates and sorts each family so address order is not policy.
func ParseAddresses(ipv4, ipv6 []string) ([]netip.Addr, []netip.Addr, error) {
	invalid := func(cause error) ([]netip.Addr, []netip.Addr, error) {
		return nil, nil, &AddressError{Code: "ingress.addresses_invalid", cause: cause}
	}
	if len(ipv4)+len(ipv6) == 0 || len(ipv4) > MaxAddressesPerFamily || len(ipv6) > MaxAddressesPerFamily {
		return invalid(nil)
	}
	result := [2][]netip.Addr{make([]netip.Addr, 0, len(ipv4)), make([]netip.Addr, 0, len(ipv6))}
	for family, values := range [][]string{ipv4, ipv6} {
		for _, value := range values {
			address, err := netip.ParseAddr(value)
			if err != nil {
				return invalid(err)
			}
			if address.Zone() != "" || address.Is4In6() || address.String() != value || address.Is4() != (family == 0) {
				return invalid(nil)
			}
			result[family] = append(result[family], address)
		}
		slices.SortFunc(result[family], netip.Addr.Compare)
		if len(slices.Compact(slices.Clone(result[family]))) != len(result[family]) {
			return invalid(errors.New("ingress address is configured more than once"))
		}
	}
	return result[0], result[1], nil
}

func AddressStrings(addresses []netip.Addr) []string {
	result := make([]string, len(addresses))
	for i, address := range addresses {
		result[i] = address.String()
	}
	return result
}
