package megamind

import (
	"github.com/pocketbase/pocketbase/core"
)

// itemProjection is the typed projection of an item (parts, author, thread)
// read by a v7 runtime.
func itemProjection(r *core.Record, data map[string]any, files []map[string]any) map[string]any {
	var parts []map[string]any
	_ = r.UnmarshalJSONField("parts", &parts)
	if parts == nil {
		parts = []map[string]any{}
		if body := r.GetString("body"); body != "" {
			parts = append(parts, map[string]any{"type": "text", "text": body, "provenance": "data"})
		}
	}
	for _, f := range files {
		part := map[string]any{"type": "file", "name": f["name"], "size": f["size"], "mime": f["mime"]}
		if expiry := omniStamp(r.GetDateTime("expires_at").Time()); expiry != "" {
			part["expires_at"] = expiry
		}
		parts = append(parts, part)
	}
	author := map[string]any{"actor": r.GetString("from_person")}
	if session := r.GetString("from_session"); session != "" && data["browser_origin"] != true && omniArgString(data, "private_session") == "" {
		author["session"] = session
	}
	if data["operator_origin"] == true {
		author["operator"] = true
	}
	out := map[string]any{"id": r.Id, "thread": omniReplyThread(r), "parts": parts,
		"at": omniStamp(r.GetDateTime("created").Time()), "author": author}
	if repo := omniArgString(data, "repo_key"); repo != "" {
		out["repo"] = repo
	}
	if room := omniArgString(data, "room_id"); room != "" {
		out["room"] = room
	}
	var refs []map[string]any
	if r.UnmarshalJSONField("refs", &refs) == nil && len(refs) > 0 {
		out["refs"] = refs
	}
	return out
}

const omniOwnerOAuthProvenance = "owner_oauth"

// A present Part array (even [] for an attachment-only send) marks stamped
// delivery. SQLite NULL, JSON null and historical empty strings are legacy.
func omniStampedParts(r *core.Record) bool {
	parts := r.GetString("parts")
	return parts != "" && parts != "null"
}

func omniStampedPartsSQL(field string) string {
	return "COALESCE(" + field + ", '') NOT IN ('', 'null')"
}
