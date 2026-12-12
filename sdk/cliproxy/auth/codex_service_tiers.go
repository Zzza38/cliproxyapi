package auth

import (
	"context"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"golang.org/x/sync/errgroup"
)

type codexUltrafastTierSource interface {
	CodexUltrafastTiers(context.Context, *Auth, string) map[string]map[string]any
}

// CodexUltrafastTiers returns upstream tier metadata by public model ID.
// One enabled account registered for the route is sufficient evidence.
func (m *Manager) CodexUltrafastTiers(ctx context.Context, modelIDs []string, clientVersion string) map[string]map[string]any {
	exec, _ := m.Executor("codex")
	source, ok := exec.(codexUltrafastTierSource)
	if !ok || len(modelIDs) == 0 {
		return nil
	}
	tiers := make(map[string]map[string]any)
	reg := registry.GetGlobalRegistry()
	var mu sync.Mutex
	var probes errgroup.Group
	probes.SetLimit(8)
	for _, auth := range m.List() {
		if ctx.Err() != nil {
			break
		}
		if auth.Disabled || auth.Status == StatusDisabled || executorKeyFromAuth(auth) != "codex" {
			continue
		}
		registrationEpoch := reg.ClientRegistrationEpoch(auth.ID)
		routes := make(map[string]string)
		for _, id := range modelIDs {
			if reg.ClientSupportsModel(auth.ID, id) {
				routes[id] = thinking.ParseSuffix(m.ResolveExecutionModel(auth, id)).ModelName
			}
		}
		if len(routes) == 0 {
			continue
		}
		probes.Go(func() error {
			if ctx.Err() != nil {
				return nil
			}
			probeCtx := ctx
			if rt := m.roundTripperFor(auth); rt != nil {
				probeCtx = context.WithValue(ctx, "cliproxy.roundtripper", rt)
			}
			upstreamTiers := source.CodexUltrafastTiers(probeCtx, auth, clientVersion)
			if len(upstreamTiers) == 0 {
				return nil
			}
			current, ok := m.GetByID(auth.ID)
			if !ok || current.Disabled || current.Status == StatusDisabled ||
				current.RegistrationEpoch != auth.RegistrationEpoch || current.CredentialVersion != auth.CredentialVersion ||
				reg.ClientRegistrationEpoch(auth.ID) != registrationEpoch {
				return nil
			}
			mu.Lock()
			defer mu.Unlock()
			for id, upstream := range routes {
				if tier := upstreamTiers[upstream]; tier != nil && tiers[id] == nil {
					tiers[id] = tier
				}
			}
			return nil
		})
	}
	_ = probes.Wait()
	return tiers
}
