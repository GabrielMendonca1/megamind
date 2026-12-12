//go:build testing

package megamind_test

import (
	"testing"

	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOmniPasswordResetTemplate(t *testing.T) {
	testHub, _ := beszelTests.NewTestHub(t.TempDir())
	defer testHub.Cleanup()

	usersCollection, err := testHub.FindCollectionByNameOrId("users")
	require.NoError(t, err)

	tpl := usersCollection.ResetPasswordTemplate
	require.NoError(t, tpl.Validate())
	assert.Contains(t, tpl.Body, core.EmailPlaceholderAppURL+"/reset-password/"+core.EmailPlaceholderToken)
	assert.NotContains(t, tpl.Body, "/_/")
}
