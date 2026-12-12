package megamind_test

import (
	"io"
	"log"
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

func TestCheckConfig(t *testing.T) {
	t.Setenv("MEGAMIND_STRICT_CONFIG", "")
	t.Setenv("MEGAMIND_TENANT", "lumen")
	t.Setenv("MEGAMIND_DOMAIN", "hub.lumen.example")
	t.Setenv("MEGAMIND_SSH_HOST", "ssh.lumen.example")
	t.Setenv("MEGAMIND_GITHUB_ORG", "lumen")
	t.Setenv("APP_URL", "")
	logger := log.New(io.Discard, "", 0)
	require.NoError(t, megamind.CheckConfig(logger))
	require.Equal(t, "https://hub.lumen.example", megamind.BaseURL())
	t.Setenv("MEGAMIND_DOMAIN", "")
	require.ErrorContains(t, megamind.CheckConfig(logger), "MEGAMIND_DOMAIN or APP_URL")
	require.Empty(t, megamind.BaseURL())
	t.Setenv("APP_URL", "https://hub.lumen.example")
	require.NoError(t, megamind.CheckConfig(logger))
	t.Setenv("MEGAMIND_TENANT", "custom")
	require.ErrorContains(t, megamind.CheckConfig(logger), "reserved")
}
