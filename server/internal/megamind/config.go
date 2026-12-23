package megamind

import (
	"os"
	"strings"

	"github.com/pocketbase/pocketbase/core"
)

// Tenant is the company's slug.
func Tenant(app core.App) string { return stateOf(app).Slug }

// Name is the company's display name.
func Name(app core.App) string { return stateOf(app).Name }

// APIPrefix is where the company's routes are.
func APIPrefix(app core.App) string { return "/api/" + Tenant(app) }

// BaseURL is the public address of the server.
func BaseURL(app core.App) string { return stateOf(app).URL }

// env reads a setting: <COMPANY>_<KEY> for this company, else MEGAMIND_<KEY>.
func env(app core.App, key string) string {
	if value := os.Getenv(ownKey(app, key)); value != "" {
		return value
	}
	return os.Getenv("MEGAMIND_" + key)
}

// ownKey is the name of a setting for this company alone.
func ownKey(app core.App, key string) string {
	return strings.ToUpper(strings.ReplaceAll(Tenant(app), "-", "_")) + "_" + key
}

func SSHHost(app core.App) string   { return strings.TrimSpace(env(app, "SSH_HOST")) }
func GitHubOrg(app core.App) string { return strings.TrimSpace(env(app, "GITHUB_ORG")) }

func MCPServerName(app core.App) string {
	if name := env(app, "MCP_SERVER_NAME"); name != "" {
		return name
	}
	return Tenant(app) + "-megamind"
}
