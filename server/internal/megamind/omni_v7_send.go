package megamind

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

func omniV7KnownKeys(m map[string]any, keys ...string) bool {
	for key := range m {
		known := false
		for _, k := range keys {
			if key == k {
				known = true
				break
			}
		}
		if !known {
			return false
		}
	}
	return true
}

func omniV7SendShape(v any) bool {
	a, ok := v.(map[string]any)
	if !ok || !omniV7KnownKeys(a, "session_id", "request_id", "to", "thread", "reply_to", "repo", "body", "parts", "refs", "include_user_request", "turn_origin", "prompt_parts", "project_id") || !omniArgUUID(a["session_id"]) || !omniArgUUID(a["request_id"]) {
		return false
	}
	if a["to"] == nil && a["thread"] == nil && a["reply_to"] == nil || a["body"] != nil && a["parts"] != nil {
		return false
	}
	for key, check := range map[string]func(any) bool{
		"to": omniArgAddress6, "thread": omniV7RefOrID, "reply_to": omniV7RefOrID, "repo": omniMatch(omniRepoKey), "body": omniArgBody, "include_user_request": omniBool, "project_id": omniArgID,
	} {
		if x, ok := a[key]; ok && !check(x) {
			return false
		}
	}
	return true
}

func omniV7ReplyRef(v any) bool {
	raw, ok := v.(string)
	if !ok {
		return false
	}
	kind, id, ok := strings.Cut(raw, ":")
	return ok && (kind == "chat" || kind == "direct" || kind == "request") && omniRecordID.MatchString(id)
}

// omniV7RefOrID accepts a typed reference or the bare record id that the
// Megamind app and the legacy tools show; omniV7TypedRef types the latter.
func omniV7RefOrID(v any) bool {
	raw, ok := v.(string)
	return ok && (omniV7ReplyRef(raw) || omniRecordID.MatchString(raw))
}

// omniV7TypedRef returns kind:id for a bare record id found among requests,
// direct messages and chat messages, and any other value unchanged.
func omniV7TypedRef(app core.App, ref string) string {
	if !omniRecordID.MatchString(ref) {
		return ref
	}
	for _, kind := range []string{"request", "direct", "chat"} {
		name := map[string]string{"chat": "mm_chat_messages", "direct": "mm_messages", "request": "mm_requests"}[kind]
		if _, err := app.FindRecordById(name, ref); err == nil {
			return kind + ":" + ref
		}
	}
	return "request:" + ref
}

func omniV7RefRecord(app core.App, ref string) (*core.Record, *omniFailure) {
	if !omniV7ReplyRef(ref) {
		return nil, omniFail("invalid_request")
	}
	kind, id, _ := strings.Cut(ref, ":")
	name := map[string]string{"chat": "mm_chat_messages", "direct": "mm_messages", "request": "mm_requests"}[kind]
	r, err := app.FindRecordById(name, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, omniFail("not_found")
	}
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if !r.GetDateTime("expires_at").Time().After(time.Now()) {
		return nil, omniFail("not_found")
	}
	return r, nil
}

func omniV7CommittedOrigin(s omniScope, agent *core.Record, ref string) (bool, *omniFailure) {
	r, f := omniV7RefRecord(s.app, ref)
	if f != nil {
		return false, f
	}
	p := dbx.Params{"actor": s.user.Id, "device": s.device.Id, "session": agent.GetString("session_id"), "id": r.Id}
	condition := "i.kind = 'message' AND i.item = {:id}"
	switch r.Collection().Name {
	case "mm_chat_messages":
		condition = "i.kind = 'chat' AND EXISTS (SELECT 1 FROM mm_chat_wakes w WHERE w.message = {:id} AND w.id=i.item)"
	case "mm_requests":
		condition = "i.kind IN ('request','task') AND i.item = {:id}"
	}
	var matched int
	if err := s.app.DB().NewQuery(`SELECT EXISTS (SELECT 1 FROM mm_inbox_intake i WHERE i.recipient = {:actor} AND i.device = {:device}
 AND i.session = {:session} AND i.state = 'committed' AND ` + condition + `)`).Bind(p).Row(&matched); err != nil {
		return false, omniFail("upstream_unavailable")
	}
	if matched == 0 {
		return false, nil
	}
	var parts []map[string]any
	_ = r.UnmarshalJSONField("parts", &parts)
	actor := r.GetString("author")
	if actor == "" {
		actor = r.GetString("from_owner")
	}
	if _, f := omniCurrentUser(s.app, actor); f != nil {
		return false, nil
	}
	for _, part := range parts {
		switch part["provenance"] {
		case "direct_human", "human_prompt", "member_agent", omniOwnerOAuthProvenance:
			return true, nil
		}
	}
	return false, nil
}

func omniV7SendParts(s omniScope, agent *core.Record, a map[string]any) ([]map[string]any, string, *omniFailure) {
	provenance := "data"
	local := false
	if s.device.GetString("source") == "oauth" {
		if !omniOwnerOAuthOrigin(a) {
			return nil, "", omniFail("forbidden")
		}
		provenance = omniOwnerOAuthProvenance
	} else if raw, exists := a["turn_origin"]; exists {
		origin, ok := raw.(map[string]any)
		if !ok || !omniV7KnownKeys(origin, "kind", "tenant", "reply_ref") {
			return nil, "", omniFail("invalid_request")
		}
		switch origin["kind"] {
		case "local_user":
			if origin["tenant"] != nil || origin["reply_ref"] != nil {
				return nil, "", omniFail("invalid_request")
			}
			provenance, local = "member_agent", true
		case "member":
			if origin["tenant"] != "omni" && origin["tenant"] != "arca" || !omniV7ReplyRef(origin["reply_ref"]) {
				return nil, "", omniFail("invalid_request")
			}
			if origin["tenant"] == Tenant() {
				verified, f := omniV7CommittedOrigin(s, agent, omniArgString(origin, "reply_ref"))
				if f != nil {
					return nil, "", f
				}
				if !verified {
					return nil, "", omniFail("forbidden")
				}
				provenance = "member_agent"
			}
		case "operator", "data":
			if origin["tenant"] != nil || origin["reply_ref"] != nil {
				return nil, "", omniFail("invalid_request")
			}
		default:
			return nil, "", omniFail("invalid_request")
		}
	}
	parts := []map[string]any{}
	var text []string
	if body := omniArgString(a, "body"); body != "" {
		parts = append(parts, omniTextPart(body, provenance))
		text = append(text, body)
	}
	if raw, exists := a["parts"]; exists {
		input, ok := raw.([]any)
		if !ok || len(input) < 1 || len(input) > 25 {
			return nil, "", omniFail("invalid_request")
		}
		for _, v := range input {
			p, ok := v.(map[string]any)
			if !ok {
				return nil, "", omniFail("invalid_request")
			}
			switch p["type"] {
			case "text", "quote":
				if !omniV7KnownKeys(p, "type", "text") || !omniArgBody(p["text"]) {
					return nil, "", omniFail("invalid_request")
				}
				origin := provenance
				if p["type"] == "quote" {
					origin = "data"
				}
				t := omniArgString(p, "text")
				parts = append(parts, omniTextPart(t, origin))
				text = append(text, t)
			case "link":
				u, err := url.Parse(omniArgString(p, "url"))
				if !omniV7KnownKeys(p, "type", "url") || err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
					return nil, "", omniFail("invalid_request")
				}
				parts = append(parts, p)
				text = append(text, u.String())
			case "data":
				if !omniV7KnownKeys(p, "type", "value") || len(p) != 2 {
					return nil, "", omniFail("invalid_request")
				}
				parts = append(parts, p)
			default:
				return nil, "", omniFail("invalid_request")
			}
		}
	}
	if raw, exists := a["prompt_parts"]; exists {
		prompts, ok := raw.([]any)
		if !ok || !local || a["include_user_request"] != true || len(prompts) < 1 || len(prompts) > 25 {
			return nil, "", omniFail("invalid_request")
		}
		for _, v := range prompts {
			p, ok := v.(map[string]any)
			if !ok || !omniV7KnownKeys(p, "type", "text") || !omniArgBody(p["text"]) || p["type"] != "text" && p["type"] != "quote" {
				return nil, "", omniFail("invalid_request")
			}
			origin := "human_prompt"
			if p["type"] == "quote" {
				origin = "data"
			}
			t := omniArgString(p, "text")
			parts = append(parts, omniTextPart(t, origin))
			text = append(text, t)
		}
	} else if a["include_user_request"] == true {
		return nil, "", omniFail("invalid_request")
	}
	body := strings.Join(text, "\n\n")
	if len(body) > omniMessageBodyLimit {
		return nil, "", omniFail("invalid_request")
	}
	return parts, body, nil
}

func omniV7ChatReplyTarget(s omniScope, r *core.Record) (string, *omniFailure) {
	if !omniChatMessageVisible(s.app, r, s.user.Id) {
		return "", omniFail("not_found")
	}
	if ch := r.GetString("channel"); ch == omniChatChannel() {
		return "#" + omniChatChannel(), nil
	} else if _, ok := omniPrivateRoomOwner(ch); ok {
		return "#" + omniChatChannel(), nil
	}
	other := r.GetString("member_a")
	if other == s.user.Id {
		other = r.GetString("member_b")
	}
	if other == "" {
		return "", omniFail("not_found")
	}
	return "actor:pb:" + other, nil
}

// Direct references identify an inbox delivery to one session, not an
// actor-wide conversation. A reservation proves read offered the ref; a
// committed receipt remains usable after acknowledgement.
func omniRequireDirectReplyReceipt(s omniScope, agent, message *core.Record) *omniFailure {
	p := dbx.Params{"actor": s.user.Id, "device": s.device.Id, "session": agent.GetString("session_id"), "id": message.Id, "now": omniDate(time.Now())}
	var received int
	if err := s.app.DB().NewQuery(`SELECT EXISTS (SELECT 1 FROM mm_inbox_intake
 WHERE recipient={:actor} AND device={:device} AND session={:session} AND kind='message' AND item={:id}
 AND (state='committed' OR (state='reserved' AND expires_at>{:now})))`).Bind(p).Row(&received); err != nil {
		return omniFail("upstream_unavailable")
	}
	if received == 0 {
		return omniFail("not_found")
	}
	return nil
}

func omniToolV7Send(s omniScope, a map[string]any, attachments []*omniChatAttachment) (any, *omniFailure) {
	var out any
	err := s.app.RunInTransaction(func(tx core.App) error {
		s.app = tx
		var failure *omniFailure
		out, failure = omniToolV7SendTx(s, a, attachments)
		if failure != nil {
			return failure
		}
		return nil
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	return out, nil
}

func omniToolV7SendTx(s omniScope, a map[string]any, attachments []*omniChatAttachment) (any, *omniFailure) {
	if !omniV7SendShape(a) {
		return nil, omniFail("invalid_request")
	}
	for _, key := range []string{"reply_to", "thread"} {
		if ref, ok := a[key].(string); ok {
			a[key] = omniV7TypedRef(s.app, ref)
		}
	}
	mode, err := omniRouting(s.app)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if mode != omniRoutingV7 {
		return nil, omniFail("invalid_request")
	}
	agent, f := omniSession(s, omniArgString(a, "session_id"))
	if f != nil {
		return nil, f
	}
	oauth := s.device.GetString("source") == "oauth"
	if oauth {
		if !omniOwnerOAuthSession(s, agent) || !omniOwnerOAuthOrigin(a) {
			return nil, omniFail("forbidden")
		}
	} else if agent.GetString("agent_protocol") != "v7" || !omniV7Harness(agent.GetString("harness")) {
		return nil, omniFail("forbidden")
	}

	params := dbx.Params{"owner": s.user.Id, "request": a["request_id"]}
	var replay struct {
		Ref      string `db:"message"`
		Delivery string `db:"delivery"`
	}
	err = s.app.DB().NewQuery(`SELECT message,delivery FROM mm_v7_send_replays WHERE owner = {:owner} AND request_id = {:request}`).Bind(params).One(&replay)
	if err == nil {
		record, f := omniV7RefRecord(s.app, replay.Ref)
		if f != nil {
			return nil, f
		}
		// A replayed chat post is returned only while the caller may still
		// see it (a private room repair can move it out of reach).
		if record.Collection().Name == "mm_chat_messages" && !omniChatMessageVisible(s.app, record, s.user.Id) {
			return nil, omniFail("not_found")
		}
		var delivery map[string]any
		if json.Unmarshal([]byte(replay.Delivery), &delivery) != nil {
			return nil, omniFail("upstream_unavailable")
		}
		return map[string]any{"message": omniV7Message(record), "delivery": delivery}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, omniFail("upstream_unavailable")
	}
	if f := omniV7Scan(a, attachments); f != nil {
		return nil, f
	}
	var refs []map[string]any
	if a["refs"] != nil {
		if !omniCollab(s.app) {
			return nil, omniFail("invalid_request")
		}
		var f *omniFailure
		refs, f = omniV7Refs(s, a["refs"])
		if f != nil {
			return nil, f
		}
	}
	parts, body, f := omniV7SendParts(s, agent, a)
	if f != nil {
		return nil, f
	}
	if len(parts) == 0 && len(attachments) == 0 {
		return nil, omniFail("invalid_request")
	}
	if body == "" {
		body = "[attached content]"
	}
	room := agent.GetString("project")
	if oauth {
		// The broker's own presence has no project of its work: without a
		// room, thread or repo the item has no project context.
		room = ""
	}
	to, replyTo, thread := strings.TrimPrefix(omniArgString(a, "to"), "session:"), "", ""
	// destination is the room the caller addressed or replies in, kept apart
	// from the session's own project.
	destination := ""
	addressedPrivate := false
	var replyParent *core.Record
	if omniCollab(s.app) && strings.HasPrefix(to, "#") && to != "#"+omniChatChannel() {
		key := strings.TrimPrefix(to, "#")
		addressed, f := omniV7RoomFor(s, key)
		if f != nil {
			return nil, f
		}
		addressedPrivate = addressed.GetString("private_owner") != ""
		room, to, destination = key, "#"+omniChatChannel(), key
	}

	ref := omniArgString(a, "reply_to")
	if ref == "" {
		ref = omniArgString(a, "thread")
	}
	if ref != "" {
		r, f := omniV7RefRecord(s.app, ref)
		if f != nil {
			return nil, f
		}
		var target, raw string
		root := omniReplyThread(r)
		if r.Collection().Name == "mm_chat_messages" {
			target, f = omniV7ChatReplyTarget(s, r)
			if f != nil {
				return nil, f
			}
			raw = r.Id
		} else {
			if !omniReplyParticipant(s, r) {
				return nil, omniFail("not_found")
			}
			if r.Collection().Name == "mm_messages" {
				if f := omniRequireDirectReplyReceipt(s, agent, r); f != nil {
					return nil, f
				}
			}
			replyParent = r
			kind, value, f := omniReplyDestination(r, agent)
			if f != nil {
				return nil, f
			}
			target = omniAddress(kind, value)
		}
		if supplied := omniArgString(a, "thread"); supplied != "" && supplied != root {
			return nil, omniFail("invalid_request")
		}
		if to != "" {
			t1, f := omniResolve(s, to)
			if f != nil {
				return nil, f
			}
			t2, f := omniResolve(s, target)
			if f != nil {
				return nil, f
			}
			if t1.kind != t2.kind || omniChatAddressForComparison(t1) != omniChatAddressForComparison(t2) {
				return nil, omniFail("invalid_request")
			}
		}
		// A chat parent on a private room channel replies in that room, even
		// when the parent stored no room (a hidden session's post).
		parentRoom, parentPrivate := omniPrivateRoomOfChannel(r)
		if !parentPrivate {
			if parentRoom = r.GetString("room_id"); parentRoom == "" {
				parentRoom = r.GetString("project")
			}
		}
		// The addressed room and the reply parent must not disagree about a
		// private room: the reply always lands next to its parent.
		if destination != "" && destination != parentRoom && (addressedPrivate || parentPrivate) {
			return nil, omniFail("invalid_request")
		}
		to, replyTo, thread = target, raw, root
		if rid := r.GetString("room_id"); rid != "" {
			room = rid
		} else {
			room = r.GetString("project")
		}
		destination = parentRoom
	}
	registeredRepo := agent.GetString("repo_key")
	explicitRepo := omniArgString(a, "repo")
	repo := ""
	if !agent.GetBool("hidden") || explicitRepo != "" {
		repo, f = omniProjectRepo(s.app, room, explicitRepo, registeredRepo)
	}
	if f != nil {
		return nil, f
	}
	if ref == "" && destination == "" && to != "" && !strings.HasPrefix(to, "#") {
		// A message to a person names its project: project_id ("home" for
		// none), else the sender session's. Never guessed (R2).
		if target, f := omniResolve(s, to); f == nil && target.kind == "person" {
			project, home := omniItemProject(omniArgString(a, "project_id"), room)
			if project == "" && !home {
				return nil, omniProjectRequired(s.app, target.user.Id, time.Now())
			}
			room = project
		}
	}
	s.v7 = &omniV7Metadata{parts: parts, refs: refs, repo: repo, room: room, destinationRoom: destination, thread: thread, replyParent: replyParent, operator: oauth}
	legacy := map[string]any{"session_id": agent.GetString("session_id"), "to": to, "body": body, "request_id": a["request_id"], "hold_when_offline": true}
	if agent.GetBool("hidden") {
		if !omniV7Env("hidden_sessions") {
			return nil, omniFail("forbidden")
		}
		s.v7.privateOrigin = agent.GetString("session_id")
		s.v7.room = ""
	}
	if replyTo != "" {
		legacy["reply_to"] = replyTo
	}
	sent, f := omniToolSendFiles(s, legacy, attachments)
	if f != nil {
		return nil, f
	}
	out := sent.(map[string]any)
	id := omniArgString(out, "id")
	if id == "" {
		return nil, omniFail("upstream_unavailable")
	}
	var record *core.Record
	for _, table := range []string{"mm_chat_messages", "mm_messages"} {
		record, err = s.app.FindRecordById(table, id)
		if err == nil {
			break
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, omniFail("upstream_unavailable")
		}
	}
	if record == nil {
		return nil, omniFail("upstream_unavailable")
	}

	delivery, err := json.Marshal(out["delivery"])
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	params["message"], params["delivery"] = omniTypedMessageID(record), string(delivery)
	if _, err = s.app.DB().NewQuery(`INSERT INTO mm_v7_send_replays(owner,request_id,message,delivery) VALUES ({:owner},{:request},{:message},{:delivery})`).Bind(params).Execute(); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	return map[string]any{"message": omniV7Message(record), "delivery": out["delivery"]}, nil
}

func omniChatAddressForComparison(t *omniTarget) string {
	switch t.kind {
	case "channel", "person":
		return omniChatAddress(t)
	default:
		return omniTargetAddress(t)
	}
}
