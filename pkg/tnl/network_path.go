package tnl

import (
	"context"

	"github.com/madebyentropy/tnl/internal/observability"
)

// NetworkPath describes the accepted visitor connection carrying a request.
// empty regions, transport, or traceparent are unknown. a keep-alive connection
// shares its path across requests; a new connection may use a different relay.
type NetworkPath = observability.NetworkPath

// NetworkPathFromContext returns trusted tunnel metadata for a public endpoint
// request. it never reads HTTP headers. connector and ordinary local requests
// currently have no public network path.
func NetworkPathFromContext(ctx context.Context) (NetworkPath, bool) {
	return observability.NetworkPathFromContext(ctx)
}
