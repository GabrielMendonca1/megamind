//go:build testing

package hub_test

import (
	"testing"

	_ "github.com/henrygd/beszel/internal/migrations"
	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestNewUserGetsDefaultRole(t *testing.T) {
	app, err := beszelTests.NewTestHub(t.TempDir())
	require.NoError(t, err)
	defer app.Cleanup()

	user, err := beszelTests.CreateUser(app, "role@example.com", "password123")
	require.NoError(t, err)
	stored, err := app.FindRecordById("users", user.Id)
	require.NoError(t, err)
	require.Equal(t, "user", stored.GetString("role"))

	readonly, err := beszelTests.CreateUserWithRole(app, "readonly@example.com", "password123", "readonly")
	require.NoError(t, err)
	stored, err = app.FindRecordById("users", readonly.Id)
	require.NoError(t, err)
	require.Equal(t, "readonly", stored.GetString("role"), "an explicit role is kept")
}

func TestAuthSettings(t *testing.T) {
	t.Setenv("MEGAMIND_EMAIL_CODE_LOGIN", "")
	t.Setenv("DISABLE_PASSWORD_AUTH", "")
	t.Setenv("APP_URL", "https://hub.example.test")
	app, err := beszelTests.NewTestHub(t.TempDir())
	require.NoError(t, err)
	defer app.Cleanup()

	require.Equal(t, "https://hub.example.test", app.Settings().Meta.AppURL)
	users, err := app.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	require.True(t, users.PasswordAuth.Enabled)
	require.Equal(t, []string{"email"}, users.PasswordAuth.IdentityFields)
	require.Nil(t, users.CreateRule, "no self sign-up")
	require.False(t, users.OTP.Enabled)
	require.False(t, users.MFA.Enabled)
	require.Contains(t, users.ResetPasswordTemplate.Body, "/reset-password/")
	superusers, err := app.FindCollectionByNameOrId(core.CollectionNameSuperusers)
	require.NoError(t, err)
	require.False(t, superusers.MFA.Enabled)

	t.Setenv("DISABLE_PASSWORD_AUTH", "true")
	t.Setenv("MEGAMIND_EMAIL_CODE_LOGIN", "true")
	require.NoError(t, app.SetCollectionAuthSettings())
	users, err = app.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	require.False(t, users.PasswordAuth.Enabled)
	require.True(t, users.OTP.Enabled, "e-mail code sign-in")
	require.False(t, users.MFA.Enabled)
}
