package channels

import (
	"context"
	"encoding/base64"
	"errors"
	"mime"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A short piece of text, not the raw message, its HTML or any attachment.
type mail struct {
	ID, From, Subject, Date, Text string
	Truncated                     bool
}

type mailPart struct {
	MIME     string                              `json:"mimeType"`
	Filename string                              `json:"filename"`
	Headers  []struct{ Name, Value string }      `json:"headers"`
	Body     struct{ Data, AttachmentID string } `json:"body"`
	Parts    []mailPart                          `json:"parts"`
}

func (g *gmail) message(ctx context.Context, label, id string) (mail, error) {
	var msg struct {
		ID      string   `json:"id"`
		Labels  []string `json:"labelIds"`
		Snippet string   `json:"snippet"`
		Payload mailPart `json:"payload"`
	}
	q := url.Values{"format": {"full"}}
	err := g.get(ctx, "messages/"+id, q, &msg)
	if errors.Is(err, errLargeMail) {
		q.Set("fields", "id,labelIds,snippet,payload(headers)")
		err = g.get(ctx, "messages/"+id, q, &msg)
	}
	if err != nil {
		return mail{}, err
	}
	// A label can go away between listing a page and reading this mail.
	if msg.ID != id || !slices.Contains(msg.Labels, label) {
		return mail{}, errGone
	}
	m := mail{ID: id}
	decoder := mime.WordDecoder{}
	for _, h := range msg.Payload.Headers {
		var field *string
		switch strings.ToLower(h.Name) {
		case "from":
			field = &m.From
		case "subject":
			field = &m.Subject
		case "date":
			field = &m.Date
		default:
			continue
		}
		if *field == "" && len(h.Value) <= 8192 {
			value, err := decoder.DecodeHeader(h.Value)
			if err != nil {
				value = h.Value
			}
			*field = mailText(strings.Join(strings.Fields(value), " "), 512)
		}
	}
	text := msg.Payload.plain(0)
	if text == "" {
		text = msg.Snippet
		m.Truncated = true
	}
	m.Text = mailText(text, 4096)
	m.Truncated = m.Truncated || len(text) > 4096
	return m, nil
}

func (p *mailPart) plain(depth int) string {
	if depth > 12 || p.Filename != "" || p.Body.AttachmentID != "" {
		return ""
	}
	for _, h := range p.Headers {
		if strings.EqualFold(h.Name, "Content-Disposition") && strings.HasPrefix(strings.ToLower(strings.TrimSpace(h.Value)), "attachment") {
			return ""
		}
	}
	kind, _, _ := strings.Cut(strings.ToLower(p.MIME), ";")
	if strings.HasPrefix(kind, "multipart/") {
		for i := range p.Parts {
			if s := p.Parts[i].plain(depth + 1); s != "" {
				return s
			}
		}
	}
	if kind != "text/plain" {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(p.Body.Data, "="))
	if err != nil {
		return ""
	}
	return string(raw)
}

func mailText(s string, limit int) string {
	var b strings.Builder
	for _, r := range s {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > limit {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}
