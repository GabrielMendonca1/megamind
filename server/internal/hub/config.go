package hub

import "github.com/henrygd/beszel/internal/megamind"

// Wrappers still used by server.go.
func companyName() string             { return megamind.Name() }
func omniChatChannel() string         { return megamind.Tenant() }
func omniEmailCodeLoginEnabled() bool { return megamind.EmailCodeLoginEnabled() }
