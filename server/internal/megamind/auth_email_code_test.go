//go:build testing

package megamind_test

import (
	"strings"
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/mails"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Omni: regressão do modo de login por código de e-mail (OMNI_EMAIL_CODE_LOGIN).

// Flag desligada: nada muda em relação ao upstream.
func TestOmniEmailCodeLoginDisabled(t *testing.T) {
	t.Setenv(megamind.OmniEmailCodeLoginEnv, "false")
	testHub, _ := beszelTests.NewTestHub(t.TempDir())
	defer testHub.Cleanup()

	usersCollection, err := testHub.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	assert.False(t, usersCollection.OTP.Enabled, "OTP deve seguir desligado sem a flag")
	assert.False(t, usersCollection.MFA.Enabled)
	assert.True(t, usersCollection.PasswordAuth.Enabled, "senha continua ligada")
	assert.NotContains(t, usersCollection.OTP.EmailTemplate.Body, "MAINFRAME")
	assert.False(t, testHub.Settings().RateLimits.Enabled, "a flag desligada preserva o comportamento legado")
}

// Flag ligada: OTP dos users ligado, MFA intocado, senha preservada,
// superusers preservados e template do Omni aplicado.
func TestOmniEmailCodeLoginEnabled(t *testing.T) {
	t.Setenv(megamind.OmniEmailCodeLoginEnv, "true")
	testHub, _ := beszelTests.NewTestHub(t.TempDir())
	defer testHub.Cleanup()

	usersCollection, err := testHub.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	assert.True(t, usersCollection.OTP.Enabled, "OTP deve ligar com a flag")
	assert.False(t, usersCollection.MFA.Enabled, "a flag não pode ligar MFA")
	assert.True(t, usersCollection.PasswordAuth.Enabled, "a flag não desliga senha (isso é DISABLE_PASSWORD_AUTH)")
	assert.EqualValues(t, 6, usersCollection.OTP.Length)
	assert.EqualValues(t, 600, usersCollection.OTP.Duration)
	// limites nativos do PocketBase para OTPConfig.Duration
	assert.GreaterOrEqual(t, usersCollection.OTP.Duration, int64(10))
	assert.LessOrEqual(t, usersCollection.OTP.Duration, int64(86400))
	require.NoError(t, usersCollection.OTP.Validate())

	superusersCollection, err := testHub.FindCollectionByNameOrId(core.CollectionNameSuperusers)
	require.NoError(t, err)
	assert.False(t, superusersCollection.OTP.Enabled, "superusers não entram no modo de código por e-mail")
	assert.False(t, superusersCollection.MFA.Enabled)
	assert.True(t, superusersCollection.PasswordAuth.Enabled)

	// signup aberto continua bloqueado
	assert.Nil(t, usersCollection.CreateRule)

	limits := testHub.Settings().RateLimits
	assert.True(t, limits.Enabled, "OTP de seis dígitos não pode operar sem rate limit")
	requestRule, ok := limits.FindRateLimitRule(
		[]string{"users:requestOTP", "*:requestOTP"},
		core.RateLimitRuleAudienceAll,
		core.RateLimitRuleAudienceGuest,
	)
	require.True(t, ok)
	assert.Equal(t, "users:requestOTP", requestRule.Label)
	assert.Equal(t, 3, requestRule.MaxRequests)
	assert.EqualValues(t, 60, requestRule.Duration)

	authRule, ok := limits.FindRateLimitRule(
		[]string{"users:authWithOTP", "users:auth", "*:authWithOTP", "*:auth"},
		core.RateLimitRuleAudienceAll,
		core.RateLimitRuleAudienceGuest,
	)
	require.True(t, ok)
	assert.Equal(t, "users:authWithOTP", authRule.Label)
	assert.Equal(t, 2, authRule.MaxRequests)
	assert.EqualValues(t, 60, authRule.Duration)
	require.NoError(t, limits.Validate())
}

// Template: placeholders válidos, sem link mágico; logo pública fixa, sem tracking.
func TestOmniEmailCodeLoginTemplate(t *testing.T) {
	t.Setenv("MEGAMIND_DOMAIN", "mainframe.ogtecnologia.com.br")
	t.Setenv(megamind.OmniEmailCodeLoginEnv, "true")
	testHub, _ := beszelTests.NewTestHub(t.TempDir())
	defer testHub.Cleanup()

	usersCollection, err := testHub.FindCollectionByNameOrId("users")
	require.NoError(t, err)

	tpl := usersCollection.OTP.EmailTemplate
	require.NoError(t, tpl.Validate())

	// placeholder do código (o que mails.SendRecordOTP resolve)
	assert.Contains(t, tpl.Body, core.EmailPlaceholderOTP)
	assert.Contains(t, tpl.Subject, core.EmailPlaceholderAppName)
	assert.Contains(t, tpl.Body, "MAINFRAME")

	// nada de token/link de verificação ou reset (não é magic link)
	assert.NotContains(t, tpl.Body, core.EmailPlaceholderToken)
	assert.NotContains(t, tpl.Body, "confirm-verification")
	assert.NotContains(t, tpl.Body, "confirm-password-reset")

	// Logo pública PNG é a única referência remota; sem fonte, script ou tracking.
	assert.NotContains(t, strings.ToLower(tpl.Body), "<script")
	assert.NotContains(t, strings.ToLower(tpl.Body), "http://")
	assert.Equal(t, 1, strings.Count(tpl.Body, "https://"))
	assert.Contains(t, tpl.Body, `src="https://mainframe.ogtecnologia.com.br/static/icon.png"`)
	assert.Contains(t, tpl.Body, `width="40" height="40"`)
	assert.NotContains(t, tpl.Body, "#fe5420")
	assert.Contains(t, tpl.Body, "Válido por 10 minutos")

	// resolve como o PocketBase resolveria
	subject, body := tpl.Resolve(map[string]any{
		core.EmailPlaceholderAppName: "Omni",
		core.EmailPlaceholderOTP:     "123456",
		core.EmailPlaceholderOTPId:   "otp_id_1",
		core.EmailPlaceholderAppURL:  "https://mainframe.ogtecnologia.com.br",
	})
	assert.Equal(t, "Seu código de acesso ao Omni", subject)
	assert.Contains(t, body, "123456")
	assert.NotContains(t, body, "{")
}

// E-mail renderizado pelo pipeline do PocketBase (mailer de teste, nada sai da máquina).
func TestOmniEmailCodeLoginRenderedEmail(t *testing.T) {
	t.Setenv("MEGAMIND_DOMAIN", "mainframe.ogtecnologia.com.br")
	t.Setenv(megamind.OmniEmailCodeLoginEnv, "true")
	testHub, _ := beszelTests.NewTestHub(t.TempDir())
	defer testHub.Cleanup()

	user, err := beszelTests.CreateUser(testHub, "codigo@example.com", "password123")
	require.NoError(t, err)

	require.NoError(t, mails.SendRecordOTP(testHub, user, "otp_record_id", "482913"))
	require.Equal(t, 1, testHub.TestMailer.TotalSend())

	msg := testHub.TestMailer.LastMessage()
	assert.Equal(t, "codigo@example.com", msg.To[0].Address)
	assert.Equal(t, "Seu código de acesso ao Omni", msg.Subject)
	assert.Contains(t, msg.HTML, "482913", "o código precisa aparecer no corpo")
	assert.Contains(t, msg.HTML, "MAINFRAME")
	assert.Contains(t, msg.HTML, "https://mainframe.ogtecnologia.com.br/static/icon.png")
	assert.NotContains(t, msg.HTML, "otp_record_id", "o otpId não vai no e-mail")
	assert.NotContains(t, msg.HTML, "password")
}

// Idempotência: reaplicar as settings não muda o resultado.
func TestOmniEmailCodeLoginIdempotent(t *testing.T) {
	t.Setenv(megamind.OmniEmailCodeLoginEnv, "true")
	testHub, _ := beszelTests.NewTestHub(t.TempDir())
	defer testHub.Cleanup()

	usersCollection, err := testHub.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	before := usersCollection.OTP

	require.NoError(t, testHub.SetCollectionAuthSettings())

	usersCollection, err = testHub.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	assert.Equal(t, before, usersCollection.OTP)
}
