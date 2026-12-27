package redact

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestText(t *testing.T) {
	raw, err := os.ReadFile("../../../contract/session-text.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		Secrets, Removed, Cut, Lost, Kept []string
		OlderAgent                        []string `json:"older_agent"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases.Secrets) < 5 || len(cases.Removed) < 20 || len(cases.OlderAgent) < 5 || len(cases.Cut) < 5 || len(cases.Kept) < 10 {
		t.Fatalf("cases: %v", err)
	}
	for _, list := range [][]string{cases.Removed, cases.OlderAgent, cases.Cut} {
		for _, text := range list {
			got := Text(text)
			for _, secret := range cases.Secrets {
				// Half of one is too much too.
				for i, part := range []string{secret, secret[:len(secret)/2], secret[len(secret)/2:]} {
					if (i == 0 || len(part) > 5) && strings.Contains(got, part) {
						t.Errorf("%q\n shows %q in %q", text, part, got)
					}
				}
			}
			if again := Text(got); again != got {
				t.Errorf("%q became %q, then %q", text, got, again)
			}
		}
	}
	for _, text := range cases.Lost {
		if got := Text(text); got != text {
			t.Errorf("%q is recognised now (%q): move it to cut in contract/session-text.json", text, got)
		}
	}
	for _, text := range cases.Kept {
		if got := Text(text); got != text {
			t.Errorf("%q became %q", text, got)
		}
	}
	if got := Text("first line\nCookie: a=1; b=2\nlast line"); !strings.HasPrefix(got, "first line\n") || !strings.HasSuffix(got, "\nlast line") {
		t.Errorf("the lines around it are gone: %q", got)
	}
}
