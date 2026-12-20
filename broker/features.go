package main

import (
	"context"
	"encoding/json"
	"slices"
	"time"
)

// hubReadTimeout bounds one hub read of a fan-out.
const hubReadTimeout = 15 * time.Second

// hubFeatures returns the tenant flags the hub advertises in initialize.
// ok is false when the hub could not be asked.
func (b *broker) hubFeatures(ctx context.Context, grant string, c company) ([]string, bool) {
	key := catalogKey{grant, c.ID + "\x00features"}
	b.cacheMu.Lock()
	entry := b.catalogs[key]
	b.cacheMu.Unlock()
	var features []string
	if entry.result != nil && json.Unmarshal(entry.result, &features) == nil && time.Now().Before(entry.expires) {
		return features, true
	}
	reply, err := b.relay(ctx, grant, c, "initialize", map[string]any{"protocolVersion": oldProtocol, "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "megamind-broker", "version": "7"}})
	if err != nil || len(reply.Error) != 0 || len(reply.Result) > maxCachedCatalog {
		return nil, false
	}
	var result struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if json.Unmarshal(reply.Result, &result) != nil {
		return nil, false
	}
	features = []string{}
	for _, raw := range result.Capabilities {
		var flags struct {
			Features []string `json:"features"`
		}
		if json.Unmarshal(raw, &flags) == nil {
			for _, f := range flags.Features {
				if !slices.Contains(features, f) {
					features = append(features, f)
				}
			}
		}
	}
	slices.Sort(features)
	raw, _ := json.Marshal(features)
	b.cacheResult(key, raw)
	return features, true
}

func (b *broker) companyFeatures(ctx context.Context, grant string, companies []company) map[string]any {
	out := make([]any, len(companies))
	done := make(chan struct{}, len(companies))
	for i, c := range companies {
		go func() {
			defer func() { done <- struct{}{} }()
			if features, ok := b.hubFeatures(ctx, grant, c); ok {
				out[i] = map[string]any{"label": c.Label, "features": features}
			}
		}()
	}
	for range companies {
		<-done
	}
	result := map[string]any{}
	for i, c := range companies {
		if out[i] != nil {
			result[c.ID] = out[i]
		}
	}
	return result
}
