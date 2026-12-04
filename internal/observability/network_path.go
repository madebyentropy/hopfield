package observability

import (
	"context"
	"encoding/json"
	"strconv"
)

// NetworkPath is a value snapshot of one public visitor connection. regions and
// transport are omitted when unknown. process IDs identify tnl processes, not OS
// PIDs. it contains no credentials, timings, or inferred accelerator hops.
type NetworkPath struct {
	Version                      uint32 `json:"version"`
	IngressID                    string `json:"ingress_id"`
	IngressRunID                 string `json:"ingress_run_id"`
	IngressRegion                string `json:"ingress_region,omitempty"`
	RelayServiceID               string `json:"relay_service_id"`
	RelayID                      string `json:"relay_id"`
	RelayRunID                   string `json:"relay_run_id"`
	RelayRegion                  string `json:"relay_region,omitempty"`
	ServiceID                    string `json:"service_id"`
	ServiceRunID                 string `json:"service_run_id"`
	PublisherConnectionID        string `json:"publisher_connection_id"`
	ConnectionSlot               uint8  `json:"connection_slot"`
	ConnectionAssignmentRevision uint64 `json:"connection_assignment_revision,string"`
	PublisherTransport           string `json:"publisher_transport,omitempty"`
	VisitorConnectionID          string `json:"visitor_connection_id"`
	TraceParent                  string `json:"traceparent,omitempty"`
}

type networkPathKey struct{}

// UnmarshalJSON keeps usable diagnostic fields when newer peers add fields or
// change an optional observation's representation.
func (p *NetworkPath) UnmarshalJSON(wire []byte) error {
	*p = NetworkPath{}
	var fields map[string]json.RawMessage
	if json.Unmarshal(wire, &fields) != nil {
		return nil
	}
	for name, target := range map[string]*string{
		"ingress_id": &p.IngressID, "ingress_run_id": &p.IngressRunID, "ingress_region": &p.IngressRegion,
		"relay_service_id": &p.RelayServiceID, "relay_id": &p.RelayID, "relay_run_id": &p.RelayRunID,
		"relay_region": &p.RelayRegion, "service_id": &p.ServiceID, "service_run_id": &p.ServiceRunID,
		"publisher_connection_id": &p.PublisherConnectionID, "publisher_transport": &p.PublisherTransport,
		"visitor_connection_id": &p.VisitorConnectionID, "traceparent": &p.TraceParent,
	} {
		_ = json.Unmarshal(fields[name], target)
	}
	_ = json.Unmarshal(fields["version"], &p.Version)
	_ = json.Unmarshal(fields["connection_slot"], &p.ConnectionSlot)
	var revision string
	if json.Unmarshal(fields["connection_assignment_revision"], &revision) == nil {
		if value, err := strconv.ParseUint(revision, 10, 64); err == nil {
			p.ConnectionAssignmentRevision = value
		}
	}
	return nil
}

func WithNetworkPath(ctx context.Context, path NetworkPath) context.Context {
	return context.WithValue(ctx, networkPathKey{}, path)
}

func NetworkPathFromContext(ctx context.Context) (NetworkPath, bool) {
	path, ok := ctx.Value(networkPathKey{}).(NetworkPath)
	return path, ok
}
