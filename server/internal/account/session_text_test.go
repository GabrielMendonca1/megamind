package account

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

// The read of a personal session goes to an agent outside its computer: no
// credential is stored with it, nor shown from a row of an older server.
func TestPersonalReadsLoseTheirCredentials(t *testing.T) {
	raw, err := os.ReadFile("../../../contract/session-text.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		Secrets, Removed, Cut []string
		OlderAgent            []string `json:"older_agent"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	texts := slices.Concat(cases.Removed, cases.OlderAgent, cases.Cut)
	f := newFixture(t)
	mm := access(f.authenticate(t, f.signIn(t, "gabriel@example.com"), appClient, loopback))
	status(t, f.api("PUT", "/me/personal/devices/mac-device-01", mm, `{"label":"Mac","sessions":[{"session_id":"`+sessionA+`","harness":"pi","label":"One","cwd":"/x","state":"idle","note":"said Cookie: sid=`+cases.Secrets[0]+`"}]}`), 200)
	leaks := func(where, body string) {
		t.Helper()
		for _, secret := range cases.Secrets {
			if strings.Contains(body, secret) || len(secret) > 11 && strings.Contains(body, secret[len(secret)/2:]) {
				t.Errorf("%s: shows %q in %.200s", where, secret, body)
			}
		}
	}
	var note string
	if err := f.s.db.QueryRow("SELECT note FROM personal_sessions").Scan(&note); err != nil {
		t.Fatal(err)
	}
	leaks("the stored note", note)
	if _, err := f.s.db.Exec("UPDATE personal_sessions SET note=?", "said Cookie: sid="+cases.Secrets[0]); err != nil {
		t.Fatal(err)
	}
	leaks("the list", f.api("GET", "/me/personal", mm, "").Body.String())
	c := parse[personalCommand](t, f.api("POST", "/me/personal/commands", mm, `{"kind":"read","session_id":"`+sessionA+`"}`))
	status(t, f.api("GET", "/me/personal/devices/mac-device-01/commands", mm, ""), 200)
	turns := []map[string]string{}
	for _, text := range texts {
		turns = append(turns, map[string]string{"role": "user", "text": text})
	}
	result, _ := json.Marshal(map[string]any{"turns": turns, "text": strings.Join(texts, "\n\n"), "omitted": 0})
	answer, _ := json.Marshal(map[string]any{"ok": true, "result": json.RawMessage(result)})
	status(t, f.api("POST", "/me/personal/commands/"+c.ID+"/result", mm, string(answer)), 204)
	var stored string
	if err := f.s.db.QueryRow("SELECT result FROM personal_commands WHERE id=?", c.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	leaks("stored", stored)
	shown := f.api("GET", "/me/personal/commands/"+c.ID, mm, "").Body.String()
	leaks("shown", shown)
	if !strings.Contains(shown, "[REDACTED]") || !strings.Contains(shown, `"omitted":0`) {
		t.Errorf("the rest of the result is gone: %.200s", shown)
	}
	if _, err := f.s.db.Exec("UPDATE personal_commands SET result=? WHERE id=?", string(result), c.ID); err != nil {
		t.Fatal(err)
	}
	leaks("shown of an old row", f.api("GET", "/me/personal/commands/"+c.ID, mm, "").Body.String())
}
