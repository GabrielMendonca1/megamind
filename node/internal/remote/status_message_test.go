package remote

import (
	"net/http"
	"testing"
)

// The server says why, and what to do: who asked has to hear both.
func TestStatusErrorMessage(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://x.test/a", nil)
	for body, want := range map[string]string{
		`{"error":{"code":"conflict","message":"Not reviewed yet.","hint":"Report first."}}`: "Not reviewed yet. Report first.",
		`{"error":"conflict","message":"Old shape."}`:                                        "Old shape.",
		`{"error":{"code":"conflict"}}`:                                                      "",
	} {
		if got := statusError(req, http.StatusConflict, []byte(body)); got.Message != want || got.Code != "conflict" {
			t.Errorf("%s: %q %q", body, got.Code, got.Message)
		}
	}
}
