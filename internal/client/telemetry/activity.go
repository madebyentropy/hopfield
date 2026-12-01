//go:build !js

package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	api "github.com/madebyentropy/tnl/pkg/api/integrations/telemetry/v1"
)

func (c *Collector) scopeUsage(server string) bool {
	switch serverKind(server) {
	case api.ActivityServerKindHosted:
		c.boundKinds.Or(1)
	case api.ActivityServerKindSelfHosted:
		c.boundKinds.Or(2)
	}
	enabled := c.usageFor(server)
	if enabled {
		c.usageAllowed.Store(true)
	}
	return enabled
}

func (c *Collector) signalActivity(kind api.ActivityServerKind, epoch int64) {
	i := 0
	if kind == api.ActivityServerKindSelfHosted {
		i = 1
	}
	c.scopesMu.Lock()
	c.pendingActivity[i] = &epoch
	c.scopesMu.Unlock()
	select {
	case c.activity <- struct{}{}:
	default:
	}
}

func (c *Collector) observeActiveScopes() {
	c.scopesMu.Lock()
	scopes := make([]*Scope, 0, len(c.scopes))
	for s := range c.scopes {
		scopes = append(scopes, s)
	}
	c.scopesMu.Unlock()
	for _, s := range scopes {
		s.mu.Lock()
		active := s.active && !s.closed
		s.mu.Unlock()
		if active {
			s.Active()
		}
	}
}

func (c *Collector) ensureNotice(ctx context.Context, mode string) bool {
	message := "tnl sends a random installation ID, version, platform, and CI status to https://tnl.dev/api/telemetry/active on first use, limited to once daily per reporting context. Disable with `tnl telemetry off`."
	if mode == "usage" {
		message = "tnl sends installation-linked usage and connection results to https://tnl.dev/api/telemetry. Raw events expire after 90 days. Disable with `tnl telemetry off`."
	}
	return c.state.ShowTelemetryNotice(ctx, mode, func() error { return c.notice(message) }) == nil
}

func (c *Collector) sendActivity() {
	c.scopesMu.Lock()
	pending := c.pendingActivity
	c.pendingActivity = [2]*int64{}
	c.scopesMu.Unlock()
	for i, epoch := range pending {
		if epoch == nil {
			continue
		}
		kind := api.ActivityServerKindHosted
		if i == 1 {
			kind = api.ActivityServerKindSelfHosted
		}
		c.sendActivityKind(kind, *epoch)
	}
}

func (c *Collector) sendActivityKind(kind api.ActivityServerKind, epoch int64) {
	call, cancel := context.WithTimeout(c.ctx, RequestTimeout)
	defer cancel()
	p, err := c.state.TelemetryPreference(call)
	if err != nil || !p.Enabled || p.Epoch != epoch {
		return
	}
	if !c.ensureNotice(call, "minimal") {
		return
	}
	claimed, err := c.state.ClaimTelemetryActivity(call, string(kind), c.metadata.Ci, c.now(), epoch)
	if err != nil || !claimed {
		return
	}
	id, err := c.state.InstallationID(call)
	if err != nil {
		return
	}
	body, err := json.Marshal(api.Activity{SchemaVersion: 1, InstallationId: id, ServerKind: kind, Client: c.metadata})
	if err != nil || api.ValidateActivity(body) != nil {
		return
	}
	fresh, err := c.state.TelemetryPreference(call)
	if err != nil || fresh != p {
		return
	}
	request, err := http.NewRequestWithContext(call, http.MethodPost, c.activityEndpoint, bytes.NewReader(body))
	if err != nil {
		return
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "tnl")
	c.flightMu.Lock()
	if *c.preference.Load() != p {
		c.flightMu.Unlock()
		return
	}
	c.flightCancel = cancel
	c.flightMu.Unlock()
	defer func() { c.flightMu.Lock(); c.flightCancel = nil; c.flightMu.Unlock() }()
	response, err := c.client.Do(request)
	if err == nil {
		_ = response.Body.Close()
	}
}
