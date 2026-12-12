package megamind

import (
	"github.com/pocketbase/pocketbase/core"
)

// Omni customization (não existe no upstream Beszel).
//
// Modo "login por código de e-mail" do Mainframe Omni: o usuário informa o e-mail,
// recebe um código numérico e entra com ele — sem senha e sem magic link.
//
// É opt-in por env var dedicada (OmniEmailCodeLoginEnv) para não interferir no MFA
// upstream (MFA_OTP) nem no login por senha do admin. Com a flag desligada nada é
// tocado: OTP/MFA continuam exatamente como o upstream configurou.

const (
	// OmniEmailCodeLoginEnv é a flag opt-in do modo de login por código de e-mail.
	// Vale "true"; qualquer outro valor (ou ausente) mantém o comportamento upstream.
	OmniEmailCodeLoginEnv = "OMNI_EMAIL_CODE_LOGIN"

	// omniOTPLength é o tamanho do código enviado por e-mail.
	omniOTPLength = 6

	// omniOTPDuration é a validade do código em segundos (10 minutos).
	// Campo nativo do PocketBase (core.OTPConfig.Duration), aceita 10..86400.
	// O default do PocketBase é 180s, curto demais para latência de SMTP.
	omniOTPDuration int64 = 600

	omniOTPRequestRateLimitLabel = "users:requestOTP"
	omniOTPAuthRateLimitLabel    = "users:authWithOTP"
)

// omniOTPEmailSubject / omniOTPEmailBody são o template do e-mail de código.
//
// Placeholders válidos aqui são os do PocketBase: core.EmailPlaceholderAppName,
// core.EmailPlaceholderAppURL, core.EmailPlaceholderOTP e core.EmailPlaceholderOTPId
// (ver mails.SendRecordOTP). O corpo é embutido no layout HTML do PocketBase, então
// usa estilo inline, sem <html>, fonte externa ou script. A única imagem é a
// logo PNG pública da Omni, sem parâmetros de rastreamento; há texto de marca
// mesmo quando o cliente de e-mail bloqueia imagens.
const omniOTPEmailSubject = "Seu código de acesso ao " + core.EmailPlaceholderAppName

func omniOTPEmailBody() string {
	return `<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="max-width:440px;margin:0 auto;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Helvetica,Arial,sans-serif;color:#111111;background:#ffffff;">
  <tr><td style="padding:32px 0 48px;">
    <table role="presentation" cellpadding="0" cellspacing="0"><tr>
      <td style="padding-right:14px;"><img src="` + companyBaseURL() + `/static/icon.png" width="40" height="40" alt="" style="display:block;border:0;" /></td>
      <td style="font-size:22px;font-weight:600;letter-spacing:-0.5px;line-height:1.2;">` + companyName() + `<span style="display:block;margin-top:5px;font-size:11px;font-weight:400;letter-spacing:1.5px;color:#71717a;">MAINFRAME</span></td>
    </tr></table>
  </td></tr>
  <tr><td style="padding-bottom:24px;font-size:17px;line-height:1.5;">Seu código de acesso</td></tr>
  <tr><td style="padding:24px 16px;text-align:center;background:#f6f6f6;border:1px solid #eeeeee;border-radius:8px;font-family:Menlo,Consolas,monospace;font-size:34px;font-weight:500;letter-spacing:6px;line-height:1.4;">` + core.EmailPlaceholderOTP + `</td></tr>
  <tr><td style="padding-top:24px;font-size:13px;line-height:1.8;color:#52525b;">Válido por 10 minutos. Não compartilhe.</td></tr>
  <tr><td style="padding:48px 0 32px;font-size:12px;line-height:1.8;color:#71717a;">Não pediu este código? Ignore este e-mail.</td></tr>
</table>`
}

// EmailCodeLoginEnabled informa se o modo de login por código de e-mail está ligado.
func EmailCodeLoginEnabled() bool {
	value := env("EMAIL_CODE_LOGIN")
	return value == "true"
}

// ApplyEmailCodeLogin ajusta a collection users para o login por código de e-mail.
//
// Idempotente: reescreve sempre os mesmos valores, roda a cada boot (o save é feito
// pelo chamador, em setCollectionAuthSettings). No-op com a flag desligada.
//
// O que ele NÃO faz de propósito:
//   - não mexe em MFA (quem manda nisso é MFA_OTP);
//   - não mexe na collection superusers (admin continua entrando por senha);
//   - não desliga o login por senha (isso é DISABLE_PASSWORD_AUTH, aplicado só depois
//     que o SMTP estiver validado em produção);
//   - não cria, apaga nem altera nenhum registro de usuário.
func ApplyEmailCodeLogin(usersCollection *core.Collection) {
	if !EmailCodeLoginEnabled() {
		return
	}
	usersCollection.OTP.Enabled = true
	usersCollection.OTP.Length = omniOTPLength
	usersCollection.OTP.Duration = omniOTPDuration
	usersCollection.OTP.EmailTemplate = core.EmailTemplate{
		Subject: omniOTPEmailSubject,
		Body:    omniOTPEmailBody(),
	}
}

// ApplyEmailCodeRateLimits enables PocketBase's native, per-IP limiter only
// with the Omni login flag. Existing rules are retained, and an existing rule
// that is unambiguously at least as strict is never shadowed.
func ApplyEmailCodeRateLimits(settings *core.Settings) {
	if !EmailCodeLoginEnabled() {
		return
	}

	settings.RateLimits.Enabled = true
	ensureOmniRateLimit(&settings.RateLimits, core.RateLimitRule{
		Label:       omniOTPRequestRateLimitLabel,
		Audience:    core.RateLimitRuleAudienceGuest,
		MaxRequests: 3,
		Duration:    60,
	}, []string{omniOTPRequestRateLimitLabel, "*:requestOTP"})
	ensureOmniRateLimit(&settings.RateLimits, core.RateLimitRule{
		Label:       omniOTPAuthRateLimitLabel,
		Audience:    core.RateLimitRuleAudienceGuest,
		MaxRequests: 2,
		Duration:    60,
	}, []string{omniOTPAuthRateLimitLabel, "users:auth", "*:authWithOTP", "*:auth"})
}

func ensureOmniRateLimit(config *core.RateLimitsConfig, candidate core.RateLimitRule, labels []string) {
	for _, rule := range config.Rules {
		if rule.Label == candidate.Label && (rule.Audience == candidate.Audience || rule.Audience == core.RateLimitRuleAudienceAll) {
			return
		}
	}

	if rule, ok := config.FindRateLimitRule(labels, core.RateLimitRuleAudienceAll, candidate.Audience); ok &&
		rule.MaxRequests <= candidate.MaxRequests && rule.Duration >= candidate.Duration {
		return
	}

	config.Rules = append(config.Rules, candidate)
}
