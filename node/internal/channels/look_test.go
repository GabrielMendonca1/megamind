package channels

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func none(string) bool { return false }

// One sync for all chats, one sight for a chat two projects have, no word or
// number in it, and nothing of a project that is not asked for.
func TestLookWhatsApp(t *testing.T) {
	c := testClient(t)
	command(t, c, "connect", "whatsapp")
	mode(t, "0.31")
	c.Projects = append(c.Projects, Project{Server: "https://example.invalid", Person: "jo", Company: "other", Key: "blog"})
	command(t, c, "allow", "whatsapp", "Ana", "--project", "orders")
	command(t, c, "allow", "whatsapp", "Ana", "--project", "stock")
	command(t, c, "allow", "whatsapp", "Trips", "--project", "blog")
	calls := filepath.Join(os.Getenv("HOME"), "calls")
	if err := os.Remove(calls); err != nil {
		t.Fatal(err)
	}
	r := Reader{Client: c, Allowed: func(p Project) bool { return p.Company == "shop" }, Live: func() bool { return true }}
	got, err := r.Look(t.Context(), none)
	if err != nil || len(got) != 1 || got[0].Project != "orders" || got[0].Channel != "whatsapp" || len(got[0].New) != 2 ||
		!got[0].New[0].At.Equal(time.Date(2026, 12, 29, 10, 2, 0, 0, time.UTC)) {
		t.Fatal(got, err)
	}
	said, _ := json.Marshal(got)
	for _, word := range []string{"Ana", "1555", "total", "after", "@"} {
		if strings.Contains(string(said), word) {
			t.Errorf("a look says %q: %s", word, said)
		}
	}
	raw, err := os.ReadFile(calls)
	if err != nil || bytes.Count(raw, []byte(`"sync"`)) != 1 || bytes.Contains(raw, []byte("1234-567")) {
		t.Fatalf("%v\n%s", err, raw)
	}
	page, _ := read(t, r, Request{Channel: "whatsapp", Chat: got[0].Chat, Limit: 20})
	if len(page.Items) != 2 || page.Items[0].Ref != got[0].New[0].Ref {
		t.Fatal("the hive cannot open what the look names", page)
	}
	newest := got[0].New[0].Ref
	if got, err = r.Look(t.Context(), func(ref string) bool { return ref == newest }); err != nil || len(got[0].New) != 1 {
		t.Fatal(got, err)
	}
	if list, _ := read(t, r, Request{}); len(list.Items) != 2 || list.Items[0].Project != "orders" {
		t.Fatal("the hive does not see which project a chat is for", list)
	}
}

// Gmail gives ids and dates here, and is not asked for what is known.
func TestLookGmail(t *testing.T) {
	f := newGoogle(t)
	if err := f.connect(); err != nil {
		t.Fatal(err)
	}
	command(t, f.client, "allow", "gmail", "Invoices", "--project", "orders")
	f.get = func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		switch strings.TrimPrefix(req.URL.Path, "/gmail/v1/users/me/") {
		case "messages":
			if q.Get("labelIds") != "Label_123" || q.Has("q") {
				t.Error("not one label", q)
			}
			fmt.Fprint(w, `{"messages":[{"id":"new"},{"id":"moved"},{"id":"../labels"}]}`)
		case "messages/new", "messages/moved":
			if q.Get("format") != "minimal" || q.Get("fields") != "id,internalDate,labelIds" {
				t.Error("asks for more than a date", q)
			}
			id := filepath.Base(req.URL.Path)
			label := map[string]string{"new": "Label_123", "moved": "INBOX"}[id]
			fmt.Fprintf(w, `{"id":%q,"internalDate":"1798538520000","labelIds":[%q]}`, id, label)
		default:
			t.Error("unexpected", req.URL)
		}
	}
	r := reader(f.client)
	got, err := r.Look(t.Context(), none)
	if err != nil || len(got) != 1 || got[0].Channel != "gmail" || len(got[0].New) != 1 || got[0].New[0].At.UnixMilli() != 1798538520000 {
		t.Fatal(got, err)
	}
	f.gets = 0
	if _, err := r.Look(t.Context(), func(string) bool { return true }); err != nil || f.gets != 1 {
		t.Fatal(f.gets, err)
	}
}
