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

func omniFeatures(app core.App) []string {
	// The one routing is eligible-first and takes personal panes: what the
	// v7 flags advertised is now always true.
	features := append(append([]string{}, omniCommsFeatures...), "inbox_cursor", omniEventsFeature, "inbox_eligible_only", "hidden_sessions")
	if omniV7Env("desktop_human_ingress") {
		features = append(features, "desktop_human_ingress")
	}
	if spaceSessionsEnabled() {
		features = append(features, spaceSessionsFeature)
	}
	return append(features, directoryFeatures(app)...)
}
