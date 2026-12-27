package redact

import (
	"os"
	"testing"
)

// mm and the server are separate modules with one rule.
func TestTheOtherCopyIsTheSame(t *testing.T) {
	var copies [2]string
	for i, module := range []string{"server", "node"} {
		raw, err := os.ReadFile("../../../" + module + "/internal/redact/redact.go")
		if err != nil {
			t.Fatal(err)
		}
		copies[i] = string(raw)
	}
	if copies[0] != copies[1] {
		t.Error("server/internal/redact/redact.go and node/internal/redact/redact.go differ: change both")
	}
}
