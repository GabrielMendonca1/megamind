package megamind

import "github.com/pocketbase/pocketbase/core"

const (
	omniPasswordResetEmailSubject = "Redefina sua senha do " + core.EmailPlaceholderAppName

	omniPasswordResetEmailBody = `<p>Olá,</p>
<p>Clique no botão abaixo para redefinir sua senha.</p>
<p>
  <a class="btn" href="` + core.EmailPlaceholderAppURL + `/reset-password/` + core.EmailPlaceholderToken + `" target="_blank" rel="noopener">Redefinir senha</a>
</p>
<p><i>Não pediu a redefinição? Ignore este e-mail.</i></p>`
)

func ApplyPasswordResetTemplate(usersCollection *core.Collection) {
	usersCollection.ResetPasswordTemplate = core.EmailTemplate{
		Subject: omniPasswordResetEmailSubject,
		Body:    omniPasswordResetEmailBody,
	}
}
