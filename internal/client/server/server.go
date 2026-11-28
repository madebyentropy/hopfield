// package clientserver selects the control URL shared by native clients.
package server

import (
	"context"

	clientstate "github.com/madebyentropy/tnl/internal/client/state"
	"github.com/madebyentropy/tnl/internal/naming"
)

const DefaultURL = naming.DefaultControlURL

func Select(ctx context.Context, state *clientstate.Database, explicit string) (string, error) {
	if explicit != "" {
		return clientstate.CanonicalServer(explicit)
	}
	server, found, err := state.SavedServer(ctx)
	if err != nil {
		return "", err
	}
	if found {
		return server, nil
	}
	return DefaultURL, nil
}
