package megamind

import (
	"cmp"
	"maps"

	"github.com/pocketbase/pocketbase/core"
)

// omniWithLabelFields adds the flat fields a client builds an item's label
// from, for every kind delivered by read: who sent it (author_kind person,
// agent or system; the person's name; the agent's label and session), the
// company, project_id, kind, and for requests the title and reply_awaited.
// The client prints only these; a field the hub cannot tell is omitted.
//
// reader is the person whose session reads the item. Their own words, typed in
// the desktop app or sent through their granted OAuth client (a personal agent),
// reach their sessions as their own: author_kind person, no agent label.
func omniWithLabelFields(app core.App, item map[string]any, r *core.Record, reader string) {
	item["company"] = Tenant(app)
	outsideShown(item, r)
	from, _ := item["from"].(map[string]any)
	session, label := omniArgString(from, "session_id"), omniArgString(from, "label")
	authorKind := "agent"
	switch omniArgString(from, "kind") {
	case "human", "person":
		authorKind = "person"
	case "system":
		authorKind = "system"
	}
	name := itemDataString(r, "from_name")
	if item["kind"] == "reply" {
		// An answer is written by whoever answered, never by the asker.
		name = omniEventUserName(app, omniRequestUpdateOwner(itemAskOf(app, r)))
	}
	if name == "" && authorKind == "person" {
		name, label = label, ""
	}
	if session != "" {
		if agent, err := sessionFind(app, session); err == nil {
			if omniChatIsDesktop(agent) {
				// Typed by the person in the desktop app.
				authorKind, label = "person", ""
			}
			if reader != "" && agent.GetString("owner") == reader && omniOwnerVoice(app, agent) {
				from = maps.Clone(from)
				delete(from, "label")
				from["kind"] = "person"
				item["from"] = from
			}
			if name == "" {
				name = omniEventUserName(app, agent.GetString("owner"))
			}
		}
	}
	name = cmp.Or(name, omniArgString(from, "handle"))
	item["author_kind"] = authorKind
	if name != "" {
		item["author_name"] = name
	}
	if authorKind == "agent" && label != "" {
		item["author_label"] = label
	}
	if session != "" && authorKind != "system" {
		item["author_session"] = session
	}
	if project := r.GetString("project"); !omniUnscopedProject(project) {
		item["project_id"] = project
	}
	if ask, ok := item["ask"].(map[string]any); ok {
		if title := omniArgString(ask, "title"); title != "" {
			item["title"] = title
		}
		if item["kind"] == "ask" {
			status := omniArgString(ask, "status")
			item["reply_awaited"] = status == "sent" || status == "accepted" || status == "in_progress"
		}
	}
	if origin := itemDataString(r, "hive"); origin != "" {
		// The hive is no person and no person's agent: what it says is never the
		// reader's own word, and what it began with is said by the server.
		for _, k := range []string{"author_name", "author_session", "from_self"} {
			delete(item, k)
		}
		item["author_kind"], item["author_label"], item["hive_origin"] = "hive", Name(app)+" hive", origin
		if isOutside(r) {
			item["hive_outside"] = true
		}
	}
}
