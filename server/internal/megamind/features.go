package megamind

import (
	"github.com/pocketbase/pocketbase/core"
)

func omniFeatures(app core.App) []string {
	// The one routing is eligible-first and takes personal panes: what the
	// v7 flags advertised is now always true.
	features := append(append([]string{}, omniCommsFeatures...), "inbox_cursor", "inbox_eligible_only", "hidden_sessions", companyBoardFeature, teamsFeature, workersFeature, hiveFeature, hiveAppFeature)
	if spaceSessionsEnabled(app) {
		features = append(features, spaceSessionsFeature)
	}
	return append(features, serverFeatures(app)...)
}

// serverFeatures are names clients look for. All but the last are always on;
// they date from when each was switched on hub by hub.
func serverFeatures(app core.App) []string {
	features := []string{"account_login", "member_gate", "device_prefs", directoryInboxOpenFeature, "projects_v1"}
	if opsV1(app) {
		features = append(features, "ops_v1")
	}
	return features
}
