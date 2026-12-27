//go:build testing

package megamind

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/henrygd/beszel/internal/redact"
)

// What mm has cleaned is not refused by the server for a word like "token="
// that is left: the whole transcript would be lost.
func TestCleanedTextIsNotRefused(t *testing.T) {
	raw, err := os.ReadFile("../../../contract/session-text.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct{ Removed, Cut []string }
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases.Removed) == 0 {
		t.Fatal(err)
	}
	for _, text := range slices.Concat(cases.Removed, cases.Cut) {
		if clean := redact.Text(text); omniSecretText(clean) {
			t.Errorf("%q is refused", clean)
		}
	}
}

// A turn is not lost for one credential in it. Only a secret of the deployment
// takes all of the text, also when a part of it looks like a credential.
func TestTranscriptKeepsTheRestOfATurn(t *testing.T) {
	t.Setenv("MEGAMIND_SECRET_VALUES", "a phrase of ours token=zebra99")
	turns := []any{
		map[string]any{"role": "user", "text": "use ghp_" + strings.Repeat("aB3", 12) + " to push"},
		map[string]any{"role": "user", "text": "it is a phrase of ours token=zebra99, ok"},
	}
	want := []any{
		map[string]any{"role": "user", "text": "use [REDACTED] to push"},
		map[string]any{"role": "user", "text": "[REDACTED]"},
	}
	if got := omniRedactTranscript(turns); !reflect.DeepEqual(got, want) {
		t.Errorf("%v", got)
	}
}
