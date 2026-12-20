package megamind

import (
	"github.com/pocketbase/pocketbase/core"
)

func omniFeatures(app core.App) []string {
	// The one routing is eligible-first and takes personal panes: what the
	// v7 flags advertised is now always true.
	features := append(append([]string{}, omniCommsFeatures...), "inbox_cursor", omniEventsFeature, "inbox_eligible_only", "hidden_sessions")
	if spaceSessionsEnabled() {
		features = append(features, spaceSessionsFeature)
	}
	return append(features, directoryFeatures(app)...)
}
