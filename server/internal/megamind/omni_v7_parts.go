package megamind

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Only trusted ingress constructs this metadata; a map decoded from a
// legacy tool's arguments is never passed through to these fields.
type omniV7Metadata struct {
	parts              []map[string]any
	refs               []map[string]any
	repo, room, thread string
	operator           bool
	excludeMentions    bool
	privateOrigin      string
	replyParent        *core.Record
	digestTask         *core.Record
	suppressWake       bool
	// destinationRoom is the room send authorized as the destination (a
	// "#room" address or the room of the reply parent). It selects the chat
	// channel even when a hidden session's room metadata is cleared.
	destinationRoom string
}

// chatRoom is the room whose channel a group-channel post lands on: the
// authorized destination, else the room of the metadata.
func (m *omniV7Metadata) chatRoom() string {
	if m == nil {
		return ""
	}
	if m.destinationRoom != "" {
		return m.destinationRoom
	}
	return m.room
}

func omniTextPart(text, provenance string) map[string]any {
	return map[string]any{"type": "text", "text": text, "provenance": provenance}
}

func omniStoreV7Metadata(r *core.Record, m *omniV7Metadata) {
	if m == nil {
		return
	}
	if m.parts != nil {
		r.Set("parts", m.parts)
	}
	if len(m.refs) > 0 {
		r.Set("refs", m.refs)
	}
	r.Set("repo_key", m.repo)
	r.Set("room_id", m.room)
	r.Set("thread_id", m.thread)
	r.Set("operator_origin", m.operator)
}

func omniTypedMessageID(r *core.Record) string {
	switch r.Collection().Name {
	case "mm_chat_messages":
		return "chat:" + r.Id
	case "mm_messages":
		return "direct:" + r.Id
	default:
		return "request:" + r.Id
	}
}

func omniV7Message(r *core.Record) map[string]any {
	id := omniTypedMessageID(r)
	thread := r.GetString("thread_id")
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
	actor, session := r.GetString("from_owner"), r.GetString("from_session")
	attachments := omniDirectAttachmentItems(map[string]any{}, r)["attachments"]
	if r.Collection().Name == "mm_chat_messages" {
		actor, session = r.GetString("author"), r.GetString("author_session")
		attachments = omniChatAttachmentItems(r)
	}
	if files, ok := attachments.([]map[string]any); ok {
		for _, f := range files {
			part := map[string]any{"type": "file", "name": f["name"], "size": f["size"], "mime": f["mime"]}
			if expiry := omniStamp(r.GetDateTime("expires_at").Time()); expiry != "" {
				part["expires_at"] = expiry
			}
			parts = append(parts, part)
		}
	}
	author := map[string]any{"actor": actor}
	if session != "" && !r.GetBool("browser_origin") && r.GetString("private_session") == "" {
		author["session"] = session
	}
	if r.GetBool("operator_origin") {
		author["operator"] = true
	}
	out := map[string]any{"id": id, "thread": thread, "parts": parts, "at": omniStamp(r.GetDateTime("created").Time()), "author": author}
	if repo := r.GetString("repo_key"); repo != "" {
		out["repo"] = repo
	}
	if room := r.GetString("room_id"); room != "" {
		out["room"] = room
	}
	var refs []map[string]any
	if r.UnmarshalJSONField("refs", &refs) == nil && len(refs) > 0 {
		out["refs"] = refs
	}
	return out
}

func omniProjectRepo(app core.App, project, explicit, registered string) (string, *omniFailure) {
	if project == "" {
		if explicit != "" {
			return "", omniFail("invalid_request")
		}
		return "", nil
	}
	r, err := app.FindFirstRecordByFilter("mm_projects", "key = {:key}", dbx.Params{"key": project})
	if errors.Is(err, sql.ErrNoRows) {
		if explicit == "" {
			return "", nil
		}
		// A client without the company catalog names its project after the
		// folder; a repository of some room still identifies the work.
		if _, err := app.FindFirstRecordByFilter("mm_projects", "repos ~ {:repo}", dbx.Params{"repo": `"` + explicit + `"`}); err == nil {
			return explicit, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return "", omniFail("upstream_unavailable")
		}
		return "", omniRepoNotInProjects()
	}
	if err != nil {
		return "", omniFail("upstream_unavailable")
	}
	repos := omniStringList(r, "repos")
	for _, key := range repos {
		if explicit == key || explicit == "" && registered == key {
			return key, nil
		}
	}
	if explicit != "" {
		return "", omniRepoNotInProjects()
	}
	if len(repos) == 1 {
		return repos[0], nil
	}
	return "", nil
}

const omniOwnerOAuthProvenance = "owner_oauth"

// This only authorizes writes by the session already bound by omniSession.
// A broker desktop presence is not a guarded v7 runtime or an execution target.
func omniOwnerOAuthSession(s omniScope, agent *core.Record) bool {
	return !agent.GetBool("hidden") && !agent.GetBool("closed") &&
		(omniChatIsDesktop(agent) || agent.GetString("agent_protocol") == "v7" && omniV7Harness(agent.GetString("harness"))) &&
		omniOperatorGranted(s, omniOwnerScope)
}

func omniOwnerOAuthOrigin(a map[string]any) bool {
	// OAuth authority comes only from the grant, never a client origin claim.
	if _, ok := a["turn_origin"]; ok {
		return false
	}
	if _, ok := a["prompt_parts"]; ok {
		return false
	}
	return a["include_user_request"] != true
}

func omniDesktopHuman(s omniScope, agent *core.Record, args map[string]any) (*omniV7Metadata, *omniFailure) {
	if !omniV7Env("desktop_human_ingress") {
		return nil, omniFail("invalid_request")
	}
	if s.device.GetString("source") == "oauth" || agent.GetString("harness") != omniChatDesktopHarness {
		return nil, omniFail("forbidden")
	}
	if f := omniV7Scan(args, nil); f != nil {
		return nil, f
	}
	project := agent.GetString("project")
	repo, f := omniProjectRepo(s.app, project, "", "")
	if f != nil {
		return nil, f
	}
	return &omniV7Metadata{parts: []map[string]any{omniTextPart(omniArgString(args, "body"), "direct_human")}, repo: repo, room: project}, nil
}

func omniPartsMentionText(m *omniV7Metadata, legacy string) string {
	if m == nil {
		return legacy
	}
	if m.excludeMentions {
		return ""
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

func omniV7DeliveryProjection(item map[string]any, r *core.Record) {
	if !omniStampedParts(r) && !r.GetBool("operator_origin") && !omniV7Env("inbox_eligible_only") {
		return
	}
	message := omniV7Message(r)
	item["message"], item["parts"] = message, message["parts"]
	if repo := message["repo"]; repo != nil {
		item["repo"] = repo
	}
}

func omniV7Refs(s omniScope, value any) ([]map[string]any, *omniFailure) {
	if value == nil {
		return nil, nil
	}
	values, ok := value.([]any)
	if !ok || len(values) > 25 {
		return nil, omniFail("invalid_request")
	}
	out := make([]map[string]any, 0, len(values))
	for _, v := range values {
		ref, ok := v.(map[string]any)
		if !ok || !omniV7KnownKeys(ref, "type", "value") {
			return nil, omniFail("invalid_request")
		}
		switch ref["type"] {
		case "pr", "commit", "branch", "url":
			if !omniText(1, 1024)(ref["value"]) {
				return nil, omniFail("invalid_request")
			}
		case "file":
			file, ok := ref["value"].(map[string]any)
			if !ok || !omniV7KnownKeys(file, "message", "name") || !omniV7ReplyRef(file["message"]) || !omniText(1, 800)(file["name"]) {
				return nil, omniFail("invalid_request")
			}
			record, f := omniV7RefRecord(s.app, omniArgString(file, "message"))
			if f != nil {
				return nil, f
			}
			if !omniReplyParticipant(s, record) {
				return nil, omniFail("not_found")
			}
			m := omniV7Message(record)
			found := false
			for _, p := range m["parts"].([]map[string]any) {
				if p["type"] == "file" && p["name"] == file["name"] {
					found = true
					break
				}
			}
			if !found {
				return nil, omniFail("not_found")
			}
		default:
			return nil, omniFail("invalid_request")
		}
		out = append(out, ref)
	}
	return out, nil
}

// omniRepoNotInProjects refuses an explicit repo that no project of this
// company lists, saying so (Agent e2e 2026-12-06 needed a hub-side diagnosis).
func omniRepoNotInProjects() *omniFailure {
	f := omniFailHint("invalid_request", "Omit repo, or use a repo listed by projects_list.")
	f.Detail = map[string]any{"field": "repo", "reason": "not_in_company_projects"}
	return f
}
