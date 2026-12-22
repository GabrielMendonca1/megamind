package mcp

import (
	"encoding/json"
	"testing"
)

// space_work with one field clears the other; set_space_work asks for both.
func TestOldSpaceWorkTakesEitherField(t *testing.T) {
	for in, want := range map[string]string{
		`{"goal":"ship"}`: `{"goal":"ship","tasks":[]}`,
		`{"tasks":[{"title":"docs","state":"done"}]}`: `{"goal":"","tasks":[{"title":"docs","state":"done"}]}`,
		`{}`: `{"goal":"","tasks":[]}`,
	} {
		var args map[string]json.RawMessage
		if err := json.Unmarshal([]byte(in), &args); err != nil {
			t.Fatal(err)
		}
		call, _ := aliases["space_work"].to(args)
		if got, _ := json.Marshal(call.args); call.name != "set_space_work" || string(got) != want {
			t.Errorf("%s became %s %s", in, call.name, got)
		}
	}
}
