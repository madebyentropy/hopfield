package naming

import (
	"errors"
	"net"
	"strconv"
	"strings"
)

// ValidateRelayConnectorEndpoint confines a process endpoint to the service's
// exact hostname or one child label covered by its wildcard certificate.
func ValidateRelayConnectorEndpoint(address, serverName, serviceName string) error {
	if address == "" && serverName == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(address)
	canonical, nameErr := CanonicalizeHostname(serverName)
	if err != nil || nameErr != nil || canonical != serverName || host != serverName || len(address) > 256 {
		return errors.New("relay connector endpoint is invalid")
	}
	if number, err := strconv.ParseUint(port, 10, 16); err != nil || number < 1 || strconv.FormatUint(number, 10) != port {
		return errors.New("relay connector endpoint port is invalid")
	}
	if serverName != serviceName {
		label, found := strings.CutSuffix(serverName, "."+serviceName)
		if !found || label == "" || strings.Contains(label, ".") {
			return errors.New("relay connector endpoint is outside its service certificate scope")
		}
	}
	return nil
}
