package presence

import (
	"encoding/base64"
	"errors"
	"testing"
)

// A key can be made without anybody; signing needs the person, so no test signs.
func TestCreate(t *testing.T) {
	key, err := Create(t.Context(), t.TempDir())
	if errors.Is(err, ErrUnavailable) {
		t.Skip("no chip here, or built without the helper")
	}
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := base64.StdEncoding.DecodeString(key.Public); err != nil || len(raw) != 65 || raw[0] != 4 {
		t.Fatalf("public key %q", key.Public)
	}
}
