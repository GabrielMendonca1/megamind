//go:build !darwin

package localrun

import (
	"bytes"
	"errors"
	"testing"
)

func TestUnsupported(t *testing.T) {
	if code, err := Command([]string{"run", "--heavy", "--", "true"}); code != 1 || !errors.Is(err, errUnsupported) {
		t.Fatalf("Command = %d, %v", code, err)
	}
	var out bytes.Buffer
	if err := Top([]string{"--json"}, &out); !errors.Is(err, errUnsupported) || out.Len() != 0 {
		t.Fatalf("Top = %v, %q", err, out.String())
	}
}
