package megamind

import (
	"os"
	"strings"

	"github.com/pocketbase/pocketbase/core"
)

// A tenant override, including an explicit false value, takes precedence.
func omniV7Env(feature string) bool {
	key := "MEGAMIND_" + strings.ToUpper(feature)
	v, ok := os.LookupEnv(key + "_" + strings.ToUpper(Tenant()))
	if !ok {
		v = os.Getenv(key)
	}
	return v == "1" || strings.EqualFold(v, "true")
}

type omniRoutingMode uint8

const (
	omniRoutingLegacy omniRoutingMode = iota
	omniRoutingV7
	omniRoutingPaused
)

// The per-tenant database remembers cutover, including across restarts. Do
// not fall back to legacy election once a v7 generation can exist.
func omniRouting(app core.App) (omniRoutingMode, error) {
	if omniV7Env("inbox_eligible_only") {
		var count int
		if err := app.DB().NewQuery("SELECT count(*) FROM mm_v7_cutover WHERE id = 1").Row(&count); err != nil {
			return omniRoutingPaused, err
		}
		if count == 0 {
			if _, err := app.DB().NewQuery("INSERT INTO mm_v7_cutover (id) VALUES (1) ON CONFLICT DO NOTHING").Execute(); err != nil {
				return omniRoutingPaused, err
			}
		}
		return omniRoutingV7, nil
	}
	var count int
	if err := app.DB().NewQuery("SELECT count(*) FROM mm_v7_cutover WHERE id = 1").Row(&count); err != nil {
		return omniRoutingPaused, err
	}
	if count > 0 {
		return omniRoutingPaused, nil
	}
	return omniRoutingLegacy, nil
}

func omniFeatures(app core.App) []string {
	features := append(append([]string{}, omniCommsFeatures...), "inbox_cursor", omniEventsFeature)
	if omniHumanComposerEnabled() {
		features = append(features, "human_composer")
	}
	if omniV7Env("desktop_human_ingress") {
		features = append(features, "desktop_human_ingress")
	}
	if mode, err := omniRouting(app); err == nil && mode == omniRoutingV7 {
		features = append(features, "inbox_eligible_only")
		if omniV7Env("collab_v7") {
			features = append(features, "collab_v7")
		}
		if omniV7Env("hidden_sessions") {
			features = append(features, "hidden_sessions")
		}
	}
	if spaceSessionsEnabled() {
		features = append(features, spaceSessionsFeature)
	}
	return append(features, directoryFeatures(app)...)
}
