// Package labels builds the one line that says where a Megamind item comes
// from. mm builds it once; every client prints it as is. The model reads the
// label with the item, so it can tell a teammate's message from another
// agent's output, see the company and project, and know whether a reply is
// awaited and with which id. Only fields present in the item are used.
package labels

import (
	"fmt"
	"strings"
)

type object = map[string]any

func str(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// Hub returns the label and the text (label, blank line, body) of a hub item
// delivered through read, or ok=false for items the model never sees
// (controls).
func Hub(item object, company string) (label, text string, ok bool) {
	kind := first(str(item["kind"]), "message")
	if kind == "control" {
		return "", "", false
	}
	id := first(str(item["id"]), str(item["message_id"]))
	if id == "" {
		return "", "", false
	}
	// A message is answered by its message id (send_message reply_to); the
	// item id of a chat message is its delivery record.
	if k := kind; k != "ask" && k != "request" && k != "reply" && k != "request_update" && k != "decision" && k != "approval_decision" && k != "task" {
		_, ref, _ := strings.Cut(str(item["reply_ref"]), ":")
		id = first(str(item["message_id"]), ref, id)
	}
	from, _ := item["from"].(map[string]any)
	ask, _ := item["ask"].(map[string]any)
	company = first(str(item["company"]), company)
	authorKind := first(str(item["author_kind"]), str(from["kind"]))
	person := first(str(item["author_name"]), str(item["from_owner_name"]), str(from["handle"]))
	agent := first(str(item["author_label"]), str(item["from_label"]), str(from["label"]))
	session := first(str(item["author_session"]), str(item["from_session"]), str(from["session_id"]))
	project := first(str(item["project_id"]), str(item["project"]), str(item["repo"]))
	if project == "unscoped" {
		project = ""
	}
	title := first(str(item["title"]), str(ask["title"]))
	status := first(str(item["status"]), str(ask["status"]))
	var what, how string
	switch kind {
	case "ask", "request":
		what = "request"
	case "reply", "request_update":
		what = "request update"
		if by := str(item["ended_by"]); by != "" {
			what, how = ended(id, status, by, item["interrupted"] == true, item["excerpt"] == true)
		}
	case "decision", "approval_decision":
		what = "approval decision"
	case "task":
		what = "task"
	case "channel":
		what = "channel message"
	default:
		what = "message"
		if str(item["chat_kind"]) == "channel" {
			what = "channel message"
		}
	}
	var who string
	switch authorKind {
	case "human", "person":
		who = first(person, "a person")
		if agent != "" {
			who += " (through agent " + agent + ")"
		}
		who += " [person]"
	case "system":
		who = "Megamind [system]"
	default:
		who = first(agent, "an agent")
		if person != "" {
			who += " (agent of " + person + ")"
		}
		who += " [agent]"
	}
	if how != "" && session == "" && str(item["ended_by"]) != "reported" {
		// Nobody reported. A report without a session is a person's, from the App.
		who = "a session you started"
	}
	parts := []string{"[megamind] " + what + " from " + who}
	if company != "" {
		parts = append(parts, "company "+company)
	}
	if project != "" {
		parts = append(parts, "project "+project)
	}
	if session != "" && authorKind != "system" {
		parts = append(parts, "from session "+session)
	}
	awaited, known := item["reply_awaited"].(bool)
	switch {
	case what == "request" && (awaited || !known):
		line := "reply awaited"
		if title != "" {
			line += ": " + title
		}
		parts = append(parts, line+" (answer with reply_request id "+id+")")
	case what == "request" || what == "task":
		if title != "" {
			parts = append(parts, what+": "+title)
		}
	case how != "":
		parts = append(parts, how)
	case what == "request update":
		line := "your request " + id
		if status != "" {
			line += " is " + status
		}
		if title != "" {
			line += ": " + title
		}
		parts = append(parts, line)
	default:
		if r := str(item["reply_to"]); r != "" {
			parts = append(parts, "in reply to "+r)
		}
	}
	parts = append(parts, "id "+id)
	label = strings.Join(parts, " · ")
	var body []string
	if b := str(item["body"]); b != "" {
		body = append(body, b)
	}
	if r := str(item["result"]); r != "" && r != str(item["body"]) {
		body = append(body, "Result: "+r)
	}
	if files := attachmentNames(item["attachments"]); len(files) > 0 {
		body = append(body, "Attachments: "+strings.Join(files, ", "))
	}
	if len(body) == 0 {
		body = []string{"(no text)"}
	}
	return label, label + "\n\n" + strings.Join(body, "\n\n"), true
}

func attachmentNames(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, a := range list {
		if m, ok := a.(map[string]any); ok {
			if n := str(m["name"]); n != "" {
				out = append(out, n)
			}
		}
	}
	return out
}

// Local returns the label of a message from another session on this computer.
func Local(id, fromLabel, fromHarness, fromSession, replyTo string, ask bool) string {
	return local("[agent, this computer]", id, fromLabel, fromHarness, fromSession, replyTo, ask)
}

// LocalOtherAccount is Local for a message from a session of another
// Megamind account signed in on this computer.
func LocalOtherAccount(id, fromLabel, fromHarness, fromSession, replyTo string, ask bool) string {
	return local("[agent, this computer, another account's session]", id, fromLabel, fromHarness, fromSession, replyTo, ask)
}

func local(origin, id, fromLabel, fromHarness, fromSession, replyTo string, ask bool) string {
	parts := []string{fmt.Sprintf("[megamind] local message from session %s (%s, %s) %s", first(fromLabel, "?"), first(fromHarness, "agent"), first(fromSession, "?"), origin)}
	if ask {
		parts = append(parts, "reply awaited (send_message with reply_to "+id+")")
	} else if replyTo != "" {
		parts = append(parts, "in reply to "+replyTo)
	}
	parts = append(parts, "id "+id)
	return strings.Join(parts, " · ")
}

// Held is the one-line notice for an item kept in the person's inbox until a
// session opens in its project. It is shown to the person, never to a model.
func Held(item object) string {
	what := first(str(item["kind"]), "item")
	line := "[megamind] " + what
	if t := str(item["title"]); t != "" {
		line += " \"" + t + "\""
	}
	if n := str(item["author_name"]); n != "" {
		line += " from " + n
	}
	line += " is waiting for a session in project " + first(str(item["project_id"]), "?")
	if c := str(item["company"]); c != "" {
		line += " (" + c + ")"
	}
	return line + "; open one there to receive it"
}

// IsDeliveryHeader recognizes the one-line envelopes from Hub, Local, Task, Result
// and the account connector, including older owner messages without an id.
func IsDeliveryHeader(line string) bool {
	text, ok := strings.CutPrefix(line, "[megamind] ")
	if !ok || strings.ContainsAny(text, "\r\n") {
		return false
	}
	if strings.HasPrefix(text, "message from you (the owner)") || strings.HasPrefix(text, "task · id ") {
		return true
	}
	for _, kind := range []string{"local message", "message", "channel message", "request", "request update", "approval decision", "task", "result", "last message"} {
		if strings.HasPrefix(text, kind+" from ") {
			return true
		}
	}
	return false
}
