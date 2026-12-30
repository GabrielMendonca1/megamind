// Package labels builds the one line that says where a Megamind item comes
// from. mm builds it once; every client prints it as is. The model reads the
// label with the item, so it can tell a teammate's message from another
// agent's output, see the company and project, and know whether a reply is
// awaited and with which id. Only fields present in the item are used.
package labels

import (
	"cmp"
	"fmt"
	"strings"
)

type object = map[string]any

func str(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// hiveOrigins names what a message of the hive began with. The server takes it
// from the signal, never from the hive (docs/design/hive.md).
var hiveOrigins = map[string]string{
	"github_issue": "a GitHub issue", "github_check": "a failed check at GitHub", "whatsapp": "a WhatsApp message", "gmail": "an email",
	"board": "a task on the board", "request": "a request without an answer", "person": "what a person said",
}

// Hub returns the label and the text (label, blank line, body) of a hub item
// delivered through read, or ok=false for items the model never sees
// (controls).
func Hub(item object, company string) (label, text string, ok bool) {
	kind := cmp.Or(str(item["kind"]), "message")
	if kind == "control" {
		return "", "", false
	}
	id := cmp.Or(str(item["id"]), str(item["message_id"]))
	if id == "" {
		return "", "", false
	}
	from, _ := item["from"].(map[string]any)
	ask, _ := item["ask"].(map[string]any)
	company = cmp.Or(str(item["company"]), company)
	authorKind := cmp.Or(str(item["author_kind"]), str(from["kind"]))
	person := cmp.Or(str(item["author_name"]), str(item["from_owner_name"]), str(from["handle"]))
	agent := cmp.Or(str(item["author_label"]), str(item["from_label"]), str(from["label"]))
	session := cmp.Or(str(item["author_session"]), str(item["from_session"]), str(from["session_id"]))
	project := cmp.Or(str(item["project_id"]), str(item["project"]), str(item["repo"]))
	title := cmp.Or(str(item["title"]), str(ask["title"]))
	status := cmp.Or(str(item["status"]), str(ask["status"]))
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
	default:
		// A message is answered by its message id (send_message reply_to);
		// the item id of a chat message is its delivery record.
		_, ref, _ := strings.Cut(str(item["reply_ref"]), ":")
		id = cmp.Or(str(item["message_id"]), ref, id)
		what = "message"
		if kind == "channel" || str(item["chat_kind"]) == "channel" {
			what = "channel message"
		}
	}
	var who string
	switch authorKind {
	case "human", "person":
		who = cmp.Or(person, "a person")
		if agent != "" {
			who += " (through agent " + agent + ")"
		}
		who += " [person]"
	case "system":
		who = "Megamind [system]"
	case "hive":
		who = "the " + cmp.Or(agent, "hive")
		if from := hiveOrigins[str(item["hive_origin"])]; from != "" {
			who += ", began with: " + from
		} else {
			who += ", nobody knows what it began with"
		}
		if item["hive_outside"] == true {
			who += ", words from outside in it"
		}
		person, session = "", ""
	default:
		who = cmp.Or(agent, "an agent")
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
	if project != "" && project != "unscoped" {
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
	content := str(item["body"])
	if content != "" {
		body = append(body, content)
	}
	if r := str(item["result"]); r != "" && r != content {
		body = append(body, "Result: "+r)
	}
	if files := attachmentNames(item["attachments"]); len(files) > 0 {
		body = append(body, "Attachments: "+strings.Join(files, ", "))
	}
	return label, label + "\n\n" + cmp.Or(strings.Join(body, "\n\n"), "(no text)"), true
}

func attachmentNames(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, a := range list {
		m, _ := a.(object)
		if n := str(m["name"]); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// Local returns the label of a message from another session on this computer;
// other marks a session of another Megamind account.
func Local(id, fromLabel, fromHarness, fromSession, replyTo string, ask, other bool) string {
	origin := "[agent, this computer]"
	if other {
		origin = "[agent, this computer, another account's session]"
	}
	parts := []string{fmt.Sprintf("[megamind] local message from session %s (%s, %s) %s", cmp.Or(fromLabel, "?"), cmp.Or(fromHarness, "agent"), cmp.Or(fromSession, "?"), origin)}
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
	what := cmp.Or(str(item["kind"]), "item")
	line := "[megamind] " + what
	if t := str(item["title"]); t != "" {
		line += " \"" + t + "\""
	}
	if n := str(item["author_name"]); n != "" {
		line += " from " + n
	}
	line += " is waiting for a session in project " + cmp.Or(str(item["project_id"]), "?")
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
