package redact

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// Every way to write a named credential, next to what usually surrounds it.
// The list of cases has examples; this has the combinations nobody wrote.
func TestNamedCredentialsInEveryForm(t *testing.T) {
	const secret = "Zm9vYmFyMTIzNDU2Nzg5MGFi"
	names := []string{"password", "DB_PASSWORD", "dbPassword", "client_secret", "clientSecret", "api_key", "X-Api-Key", "STRIPE_KEY", "GITLAB_TOKEN", "accessToken", "aws_secret_access_key", "senha"}
	forms := []string{`%s=%s`, `%s = %s`, `%s: %s`, `%s:%s`, `%s := "%s"`, `"%s": "%s"`, `"%s":"%s"`, `'%s': '%s'`, `%s='%s'`, `\"%s\": \"%s\"`, `\\\"%s\\\":\\\"%s\\\"`, `--%s=%s`, `%s == '%s'`, `<%s>%s</x>`, `**%s:** %s`, `**%s**: %s`, "`%s`: `%s`"}
	values := []string{secret, secret + "!", "a@b:" + secret, "x y z " + secret, "[REDACTED]" + secret, secret + "[REDACTED]", secret + " [REDACTED]"}
	around := []string{"%s", "first\n%s\nlast", "{%s}", "curl -d '{%s}' https://x.test", "100%% %s", "[REDACTED] %s", "%s [REDACTED]", "a=1&%s&b=2", "%s; %s"}
	failed := 0
	check := func(text string) {
		if got := Text(text); strings.Contains(got, secret[4:16]) || Text(got) != got {
			if failed++; failed < 30 {
				t.Errorf("%q became %q, then %q", text, got, Text(got))
			}
		}
	}
	for _, name := range names {
		for _, form := range forms {
			for _, value := range values {
				if strings.Contains(value, " ") && !strings.Contains(value, "[") && !strings.Contains(form, `"`) && !strings.Contains(form, `'`) {
					continue // without quotes nothing says where a value with spaces ends
				}
				one := fmt.Sprintf(form, name, value)
				for _, a := range around {
					text := strings.ReplaceAll(strings.ReplaceAll(a, "%s", one), "%%", "%")
					check(text)
				}
				check(url.QueryEscape(one))
				check(url.PathEscape(url.PathEscape(one)))
			}
		}
	}
	for _, scheme := range []string{"Bearer ", "Basic ", "Token ", "Digest username=a, response=", ""} {
		for _, form := range []string{"Authorization: %s", "authorization=%s", `"Authorization": "%s"`, `\"Authorization\":\"%s\"`, "Proxy-Authorization: %s", "Cookie: sid=%s", `'cookie': 'a=1; sid=%s'`, "Set-Cookie: sid=%s; Path=/"} {
			for _, a := range around {
				one := strings.ReplaceAll(form, "%s", scheme+secret)
				check(strings.ReplaceAll(strings.ReplaceAll(a, "%s", one), "%%", "%"))
				check(url.QueryEscape(one))
			}
		}
	}
	if failed > 0 {
		t.Errorf("%d forms", failed)
	}
}
