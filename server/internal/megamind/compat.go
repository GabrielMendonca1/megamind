package megamind

// Unexported aliases kept from the hub package so the moved code compiles unchanged.
func env(key string) string        { return Env(key) }
func companyName() string          { return Name() }
func companyAPIPrefix() string     { return APIPrefix() }
func companyBaseURL() string       { return BaseURL() }
func companyMCPServerName() string { return MCPServerName() }
func omniChatChannel() string      { return Tenant() }
func githubOrg() string            { return GitHubOrg() }
