//go:build !js

package telemetry

import (
	"context"

	clientserver "github.com/madebyentropy/tnl/internal/client/server"
	"github.com/madebyentropy/tnl/internal/naming"
	api "github.com/madebyentropy/tnl/pkg/api/integrations/telemetry/v1"
)

func (c *Collector) SelectedServer(ctx context.Context, explicit string, allowSaved bool) string {
	if c == nil {
		return ""
	}
	switch c.boundKinds.Load() {
	case 1:
		return naming.DefaultControlURL
	case 2, 3:
		return ""
	}
	if !allowSaved {
		return ""
	}
	server, err := clientserver.Select(ctx, c.state, explicit)
	if err != nil {
		return ""
	}
	return server
}

func (c *Collector) usageFor(server string) bool {
	return c != nil && !c.minimalOnly && !c.metadata.Ci && serverKind(server) == api.ActivityServerKindHosted
}

func onboardingEvent(event api.Event) bool {
	kind, err := event.Discriminator()
	if err != nil || kind != "command.outcome" {
		return err == nil
	}
	command, err := event.AsCommandEvent()
	if err != nil {
		return false
	}
	switch command.Payload.Command {
	case "init", "login", "publish", "connect":
		return true
	default:
		return false
	}
}
