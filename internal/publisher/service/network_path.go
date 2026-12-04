package service

import (
	"context"

	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/transport/tunnel"
	"github.com/madebyentropy/tnl/pkg/protocol/tunnelv1"
)

type publisherTransportKey struct{}

func withNetworkPath(ctx context.Context, h tunnelv1.ServiceForwardingHeader) context.Context {
	if h.PublicService == nil {
		return ctx
	}
	transport, _ := ctx.Value(publisherTransportKey{}).(tunnel.Transport)
	var regions tunnelv1.ServiceNetworkPath
	if h.NetworkPath != nil {
		regions = *h.NetworkPath
	}
	return observability.WithNetworkPath(ctx, observability.NetworkPath{
		Version:   1,
		IngressID: h.PublicService.IngressID, IngressRunID: h.PublicService.IngressRunID, IngressRegion: regions.IngressRegion,
		RelayServiceID: h.RelayServiceID, RelayID: h.RelayID, RelayRunID: h.RelayRunID, RelayRegion: regions.RelayRegion,
		ServiceID: h.ServiceID, ServiceRunID: h.ServiceRunID,
		PublisherConnectionID: h.PublisherConnectionID, ConnectionSlot: h.ConnectionSlot,
		ConnectionAssignmentRevision: h.ConnectionAssignmentRevision, PublisherTransport: string(transport),
		VisitorConnectionID: h.VisitorConnectionID, TraceParent: h.TraceContext.TraceParent,
	})
}
