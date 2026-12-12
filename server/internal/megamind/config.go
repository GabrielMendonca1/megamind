package megamind

import (
	"fmt"
	"log"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

func configuredTenant() string {
	return strings.ToLower(strings.TrimSpace(os.Getenv("MEGAMIND_TENANT")))
}

func Tenant() string {
	if tenant := configuredTenant(); tenant != "" {
		return tenant
	}
	return "omni"
}

func Env(key string) string {
	if value, ok := os.LookupEnv("MEGAMIND_" + key); ok {
		return value
	}
	return os.Getenv(strings.ToUpper(Tenant()) + "_" + key)
}

func Name() string {
	if Tenant() == "lumen" {
		return "Personal"
	}
	if name := Env("NAME"); name != "" {
		return name
	}
	if Tenant() == "omni" {
		return "Omni"
	}
	return strings.ToUpper(Tenant())
}

func APIPrefix() string {
	if prefix := Env("API_PREFIX"); prefix != "" {
		return strings.TrimRight(prefix, "/")
	}
	return "/api/" + Tenant()
}

func BaseURL() string {
	value, _ := resolveBaseURL()
	return value
}

func resolveBaseURL() (value string, explicit bool) {
	if domain := strings.TrimRight(Env("DOMAIN"), "/"); strings.TrimSpace(domain) != "" {
		return "https://" + domain, true
	}
	if appURL := strings.TrimRight(os.Getenv("APP_URL"), "/"); strings.TrimSpace(appURL) != "" {
		return appURL, true
	}
	return "", false
}

func MCPServerName() string {
	if name := Env("MCP_SERVER_NAME"); name != "" {
		return name
	}
	return Tenant() + "-megamind"
}

func SSHHost() string {
	value, _ := resolveSSHHost()
	return value
}

func resolveSSHHost() (value string, explicit bool) {
	if host := strings.TrimSpace(Env("SSH_HOST")); host != "" {
		return host, true
	}
	return "", false
}

func GitHubOrg() string {
	value, _ := resolveGitHubOrg()
	return value
}

func resolveGitHubOrg() (value string, explicit bool) {
	if org := strings.TrimSpace(Env("GITHUB_ORG")); org != "" {
		return org, true
	}
	return "", false
}

var tenantSlug = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)

// CheckConfig requires explicit tenant and origin by default.
func CheckConfig(logger *log.Logger) error {
	var invalid []string
	slug := configuredTenant()
	switch slug {
	case "www", "api", "app", "id", "personal", "none", "custom":
		invalid = append(invalid, "MEGAMIND_TENANT is reserved")
	default:
		if !tenantSlug.MatchString(slug) {
			invalid = append(invalid, "MEGAMIND_TENANT is missing or invalid")
		}
	}
	u, err := url.Parse(BaseURL())
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" {
		invalid = append(invalid, "base URL (MEGAMIND_DOMAIN or APP_URL) is missing or invalid")
	}
	if strings.TrimSpace(Env("GITHUB_TOKEN")) != "" && GitHubOrg() == "" {
		invalid = append(invalid, "MEGAMIND_GITHUB_ORG is required with GITHUB_TOKEN")
	}
	if cutover := strings.TrimSpace(os.Getenv("MEGAMIND_DIRECTORY_CUTOVER")); cutover != "" {
		if _, err := time.Parse(time.RFC3339, cutover); err != nil {
			return fmt.Errorf("invalid MEGAMIND_DIRECTORY_CUTOVER: %w", err)
		}
	}
	if len(invalid) == 0 {
		return nil
	}
	msg := strings.Join(invalid, "; ")
	if os.Getenv("MEGAMIND_STRICT_CONFIG") == "0" {
		logger.Printf("WARN Megamind config: %s", msg)
		return nil
	}
	return fmt.Errorf("invalid Megamind configuration: %s", msg)
}
