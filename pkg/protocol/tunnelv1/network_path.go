package tunnelv1

import "encoding/json"

// ServiceNetworkPath carries optional diagnostics inside the existing bounded
// forwarding frame. fields may be added without affecting admission. version is
// descriptive: readers keep recognized fields from newer versions.
type ServiceNetworkPath struct {
	Version       uint32 `json:"version,omitempty"`
	IngressRegion string `json:"ingress_region,omitempty"`
	RelayRegion   string `json:"relay_region,omitempty"`
}

// UnmarshalJSON deliberately tolerates unknown fields, absent values and
// unsupported diagnostic types. authoritative forwarding fields are validated
// separately; a malformed observation must not change connection authorization.
func (p *ServiceNetworkPath) UnmarshalJSON(wire []byte) error {
	*p = ServiceNetworkPath{}
	var fields map[string]json.RawMessage
	if json.Unmarshal(wire, &fields) != nil {
		return nil
	}
	_ = json.Unmarshal(fields["version"], &p.Version)
	_ = json.Unmarshal(fields["ingress_region"], &p.IngressRegion)
	_ = json.Unmarshal(fields["relay_region"], &p.RelayRegion)
	return nil
}
