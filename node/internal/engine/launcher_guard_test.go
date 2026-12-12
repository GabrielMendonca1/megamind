package engine

import "testing"

func TestValidCommandIDRejectsPathEscapes(t *testing.T) {
	for _, id := range []string{"", "../x", `a\b`, "a/b", "a.b", "a b"} {
		if validCommandID(id) {
			t.Fatalf("accepted %q", id)
		}
	}
	for _, id := range []string{"abc123", "cmd_01-XY"} {
		if !validCommandID(id) {
			t.Fatalf("rejected %q", id)
		}
	}
}
