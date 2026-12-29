package channels

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

func (f *fakeGoogle) inbox() *gmail {
	f.t.Helper()
	if err := f.connect(); err != nil {
		f.t.Fatal(err)
	}
	command(f.t, f.client, "allow", "gmail", "Invoices", "--project", "orders")
	_, lock, err := f.client.lock()
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = lock.Unlock() })
	g, err := f.client.openGmail(f.dir)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := g.load(); err != nil {
		f.t.Fatal(err)
	}
	return g
}

func TestGmailPagesAndMails(t *testing.T) {
	f := newGoogle(t)
	g := f.inbox()
	const search = "a+b &labelIds=TRASH"
	const next = "opaque?/&%+"
	pages, reads := 0, 0
	f.get = func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		path := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/")
		if path == "messages" {
			pages++
			if len(q["labelIds"]) != 1 || q.Get("labelIds") != "Label_123" || q.Get("q") != search || q.Get("maxResults") != "3" {
				t.Fatal("label or search changed")
			}
			switch q.Get("pageToken") {
			case "":
				fmt.Fprintf(w, `{"messages":[{"id":"gone"},{"id":"moved"},{"id":"first"}],"nextPageToken":%q}`, next)
			case next:
				fmt.Fprint(w, `{"messages":[{"id":"first"},{"id":"/../profile"},{"id":"odd"},{"id":"huge"}],"nextPageToken":"never"}`)
			default:
				t.Fatal("asked for another page after hitting the limit")
			}
			return
		}
		reads++
		if q.Get("format") != "full" {
			t.Fatal("wrong message format")
		}
		switch path {
		case "messages/gone":
			http.Error(w, private, http.StatusNotFound)
		case "messages/moved":
			fmt.Fprintf(w, `{"id":"moved","labelIds":["INBOX"],"snippet":%q}`, private)
		case "messages/first":
			long := "Hi\x1b[2J\u202e\n" + strings.Repeat("世界", 4000)
			fmt.Fprintf(w, `{"id":"first","labelIds":["INBOX","Label_123"],"payload":{"mimeType":"multipart/mixed",
			"headers":[{"name":"sUbJeCt","value":"=?UTF-8?B?Q2Fmw6k=?="},{"name":"From","value":"Pat\r\n<pat@example.invalid>"}],
			"parts":[{"mimeType":"text/plain","filename":"notes","body":{"data":"c2VjcmV0"}},
			{"mimeType":"multipart/alternative","parts":[{"mimeType":"text/html","body":{"data":"aHRtbA"}},
			{"mimeType":"text/plain; charset=utf-8","body":{"data":%q}}]}]}}`, base64.URLEncoding.EncodeToString([]byte(long)))
		case "messages/odd":
			fmt.Fprint(w, `{"id":"odd","labelIds":["Label_123"],"snippet":"the short version","payload":{"mimeType":"text/plain","body":{"data":"@@!"}}}`)
		case "messages/huge":
			if q.Has("fields") {
				fmt.Fprint(w, `{"id":"huge","labelIds":["Label_123"],"snippet":"a huge mail"}`)
			} else {
				fmt.Fprint(w, strings.Repeat("x", (4<<20)+1))
			}
		default:
			t.Fatal("unexpected message, attachment or page", path)
		}
	}
	box, err := g.list(t.Context(), "Label_123", search, 3)
	if err != nil || pages != 2 || reads != 6 || len(box.messages) != 3 || len(box.labels) != 0 {
		t.Fatalf("%v, %d pages, %d reads, %d messages", err, pages, reads, len(box.messages))
	}
	first := box.messages[0]
	if first.Subject != "Café" || first.From != "Pat <pat@example.invalid>" || !strings.HasPrefix(first.Text, "Hi[2J\n世界") ||
		!first.Truncated || !utf8.ValidString(first.Text) || len(first.Text) > 4096 {
		t.Error("did not extract a bounded plain text part and decode headers")
	}
	if box.messages[1].Text != "the short version" || box.messages[2].Text != "a huge mail" {
		t.Fatal("missing fallback for a broken or oversized mail")
	}
}

func TestGmailStopsAtRepeatedPage(t *testing.T) {
	f := newGoogle(t)
	g := f.inbox()
	pages := 0
	f.get = func(w http.ResponseWriter, r *http.Request) {
		pages++
		fmt.Fprint(w, `{"nextPageToken":"same"}`)
	}
	if _, err := g.list(t.Context(), "Label_123", "", 3); !errors.Is(err, errGoogle) || pages != 2 {
		t.Fatal(err, pages)
	}
}

func TestGmailOddParts(t *testing.T) {
	f := newGoogle(t)
	g := f.inbox()
	f.get = func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/messages") {
			fmt.Fprint(w, `{"messages":[{"id":"wrong"},{"id":"nested"},{"id":"html"},{"id":"bytes"}]}`)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
		part := mailPart{MIME: "text/plain"}
		part.Body.Data = base64.RawURLEncoding.EncodeToString([]byte(private))
		switch id {
		case "wrong":
			id = "someone-else"
		case "nested":
			for range 40 {
				part = mailPart{MIME: "multipart/mixed", Parts: []mailPart{part}}
			}
		case "html":
			part.MIME = "text/html"
		case "bytes":
			part.Body.Data = base64.RawURLEncoding.EncodeToString([]byte{'a', 0xff, 0, 'b'})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "labelIds": []string{"Label_123"}, "payload": part, "snippet": "excerpt"})
	}
	box, err := g.list(t.Context(), "Label_123", "", 5)
	if err != nil || len(box.messages) != 3 || box.messages[0].Text != "excerpt" || box.messages[1].Text != "excerpt" || box.messages[2].Text != "a�b" {
		t.Fatal(err, box.messages)
	}
}
