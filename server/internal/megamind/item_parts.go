package megamind

import (
	"strings"

	"github.com/pocketbase/pocketbase/core"
)

// Only trusted ingress constructs this metadata; a map decoded from a
// legacy tool's arguments is never passed through to these fields.
type itemStamp struct {
	parts              []map[string]any
	refs               []map[string]any
	repo, room, thread string
	operator           bool
	privateOrigin      string
	suppressWake       bool
}

// chatRoom is the room whose channel a group-channel post lands on.
func (m *itemStamp) chatRoom() string {
	if m == nil {
		return ""
	}
	return m.room
}

func omniTextPart(text, provenance string) map[string]any {
	return map[string]any{"type": "text", "text": text, "provenance": provenance}
}

func omniStoreStamp(r *core.Record, m *itemStamp) {
	if m == nil {
		return
	}
	if m.parts != nil {
		r.Set("parts", m.parts)
	}
	if len(m.refs) > 0 {
		r.Set("refs", m.refs)
	}
	if m.thread != "" {
		r.Set("thread", m.thread)
	}
	itemSetData(r, "repo_key", m.repo, "room_id", m.room, "operator_origin", m.operator)
}

// itemProjection is the typed projection of an item (parts, author, thread)
// read by a v7 runtime.
func itemProjection(r *core.Record) map[string]any {
	id := r.Id
	thread := r.GetString("thread")
	if thread == "" {
		thread = id
	}
	var parts []map[string]any
	_ = r.UnmarshalJSONField("parts", &parts)
	if parts == nil {
		parts = []map[string]any{}
		if body := r.GetString("body"); body != "" {
			parts = append(parts, omniTextPart(body, "data"))
		}
	}
	for _, f := range omniChatAttachmentItems(r) {
		part := map[string]any{"type": "file", "name": f["name"], "size": f["size"], "mime": f["mime"]}
		if expiry := omniStamp(r.GetDateTime("expires_at").Time()); expiry != "" {
			part["expires_at"] = expiry
		}
		parts = append(parts, part)
	}
	author := map[string]any{"actor": r.GetString("from_person")}
	if session := r.GetString("from_session"); session != "" && !itemDataBool(r, "browser_origin") && itemDataString(r, "private_session") == "" {
		author["session"] = session
	}
	if itemDataBool(r, "operator_origin") {
		author["operator"] = true
	}
	out := map[string]any{"id": id, "thread": thread, "parts": parts, "at": omniStamp(r.GetDateTime("created").Time()), "author": author}
	if repo := itemDataString(r, "repo_key"); repo != "" {
		out["repo"] = repo
	}
	if room := itemDataString(r, "room_id"); room != "" {
		out["room"] = room
	}
	var refs []map[string]any
	if r.UnmarshalJSONField("refs", &refs) == nil && len(refs) > 0 {
		out["refs"] = refs
	}
	return out
}

const omniOwnerOAuthProvenance = "owner_oauth"

func omniPartsMentionText(m *itemStamp, legacy string) string {
	if m == nil {
		return legacy
	}
	var texts []string
	for _, p := range m.parts {
		if p["type"] == "text" && p["provenance"] != "data" {
			texts = append(texts, omniArgString(p, "text"))
		}
	}
	return strings.Join(texts, "\n")
}

// A present Part array (even [] for an attachment-only send) marks stamped
// delivery. SQLite NULL, JSON null and historical empty strings are legacy.
func omniStampedParts(r *core.Record) bool {
	switch r.GetString("parts") {
	case "", "null":
		return false
	default:
		return true
	}
}

func omniStampedPartsSQL(field string) string {
	return "COALESCE(" + field + ", '') NOT IN ('', 'null')"
}
