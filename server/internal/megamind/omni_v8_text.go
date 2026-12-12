package megamind

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Concise text of the v8 tools: one line per item, the same data in
// structuredContent. Ids appear only where the next call needs them.

func v8maps(v any) []map[string]any {
	switch x := v.(type) {
	case []map[string]any:
		return x
	case []any:
		out := []map[string]any{}
		for _, item := range x {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	raw, _ := json.Marshal(v)
	var out []map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

func v8get(m map[string]any, keys ...string) string {
	parts := []string{}
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil && fmt.Sprint(v) != "" {
			parts = append(parts, fmt.Sprint(v))
		}
	}
	return strings.Join(parts, " ")
}

func v8session(m map[string]any) string {
	line := fmt.Sprintf("[%s] %s — %s %s", m["ref"], m["label"], m["state"], m["since"])
	if p := v8get(m, "project"); p != "" {
		line += " · " + p
	}
	if origin := v8get(m, "origin_session_id"); origin != "" {
		line += " · origin " + origin
	}
	if t := v8get(m, "task"); t != "" {
		line += " · task " + t
	}
	if p := v8get(m, "last_prompt"); p != "" {
		line += ` · "` + p + `"`
	}
	return line
}

func v8claim(m map[string]any) string {
	line := fmt.Sprintf("%s %s by %s [%s]", m["area"], m["mode"], m["by"], m["session"])
	if t := v8get(m, "task"); t != "" {
		line += " task " + t
	}
	if m["state"] == "stale" {
		line += " STALE"
	}
	return line
}

func v8board(m map[string]any) string {
	line := fmt.Sprintf("%s %s: %s", m["at"], strings.ToUpper(fmt.Sprint(m["kind"])), m["text"])
	if t := v8get(m, "task"); t != "" {
		line += " (task " + t + ")"
	}
	return line + " — " + fmt.Sprint(m["by"])
}

func omniV8StatusText(p map[string]any) string {
	var b strings.Builder
	if company := v8get(p, "company"); company != "" {
		fmt.Fprintf(&b, "Company: %s\n", company)
	}
	if me, ok := p["me"].(map[string]any); ok {
		if h, _ := me["handle"].(string); h != "" {
			fmt.Fprintf(&b, "You: @%s (%s)", h, me["name"])
		} else {
			fmt.Fprintf(&b, "You: %s (no handle)", me["name"])
		}
		if me["app_online"] == true {
			b.WriteString(", app online")
		}
		b.WriteString("\n")
	}
	if project, ok := p["project"].(map[string]any); ok {
		fmt.Fprintf(&b, "Project %s — %s", project["id"], project["title"])
		if st := v8get(project, "status"); st != "" {
			b.WriteString(" (" + st + ")")
		}
		b.WriteString("\n")
		if pr, ok := project["priority"].(map[string]any); ok {
			fmt.Fprintf(&b, "Priority: %s (%v/%v)", pr["title"], pr["done"], pr["total"])
			if next := v8get(pr, "next"); next != "" {
				b.WriteString("; next: " + next)
			}
			b.WriteString("\n")
			if blocked, ok := pr["blocked"].([]string); ok {
				for _, x := range blocked {
					b.WriteString("BLOCKED: " + x + "\n")
				}
			}
		}
	}
	if sessions := v8maps(p["sessions"]); p["sessions"] != nil {
		fmt.Fprintf(&b, "Sessions (%d):\n", len(sessions))
		for _, s := range sessions {
			b.WriteString("  " + v8session(s) + "\n")
		}
	}
	if inbox, ok := p["inbox"].(map[string]any); ok {
		asks := v8maps(inbox["asks_for_me"])
		fmt.Fprintf(&b, "Inbox: %v unread, %d asks for you\n", inbox["unread"], len(asks))
		for _, a := range asks {
			fmt.Fprintf(&b, "  ask %s from %s: %s [%s, %s]\n", a["id"], a["from"], a["title"], a["state"], a["at"])
		}
	}
	if d := v8maps(p["delegations"]); len(d) > 0 {
		b.WriteString("Your delegations:\n")
		for _, x := range d {
			fmt.Fprintf(&b, "  %s → %s: %s [%s]", x["id"], x["to"], x["title"], x["state"])
			if r := v8get(x, "result"); r != "" {
				b.WriteString(" result: " + r)
			}
			b.WriteString("\n")
		}
	}
	if people := v8maps(p["people"]); p["people"] != nil {
		fmt.Fprintf(&b, "People (%d):\n", len(people))
		for _, person := range people {
			sessions := v8maps(person["sessions"])
			fmt.Fprintf(&b, "  @%s", person["handle"])
			if person["app_online"] == true {
				b.WriteString(" (app online)")
			}
			if len(sessions) == 0 {
				b.WriteString(": no sessions\n")
				continue
			}
			b.WriteString(":\n")
			for _, s := range sessions {
				b.WriteString("    " + v8session(s) + "\n")
			}
		}
	}
	if claims := v8maps(p["claims"]); len(claims) > 0 {
		b.WriteString("Claims:\n")
		for _, c := range claims {
			b.WriteString("  " + v8claim(c) + "\n")
		}
	}
	if overlaps := v8maps(p["overlaps"]); len(overlaps) > 0 {
		b.WriteString("Overlaps:\n")
		for _, o := range overlaps {
			fmt.Fprintf(&b, "  %s ↔ %s\n", o["a"], o["b"])
		}
	}
	if board := v8maps(p["board"]); p["board"] != nil {
		fmt.Fprintf(&b, "Board (latest %d):\n", len(board))
		for _, e := range board {
			b.WriteString("  " + v8board(e) + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func omniV8ProjectsText(p map[string]any) string {
	var b strings.Builder
	if project, ok := p["project"].(map[string]any); ok {
		raw, _ := json.Marshal(project)
		return string(raw)
	}
	for _, item := range v8maps(p["items"]) {
		line := fmt.Sprintf("%s — %s", item["id"], item["title"])
		if pr := v8get(item, "priority"); pr != "" {
			line += " · priority: " + pr
		}
		if n, ok := item["blocked"]; ok {
			line += fmt.Sprintf(" · %v blocked", n)
		}
		if n, ok := item["on_my_devices"]; ok {
			line += fmt.Sprintf(" · mapped on %v of your devices", n)
		}
		b.WriteString(line + "\n")
	}
	if next := p["next_cursor"]; next != nil {
		fmt.Fprintf(&b, "more: pass cursor %q", next)
	}
	return strings.TrimRight(b.String(), "\n")
}

// omniV8ItemsText renders inbox and conversation items.
func omniV8ItemsText(p map[string]any) string {
	var b strings.Builder
	items := v8maps(p["items"])
	if len(items) == 0 {
		b.WriteString("Inbox empty.")
	}
	for _, it := range items {
		from := ""
		if f, ok := it["from"].(map[string]any); ok {
			from = v8get(f, "label")
			if h := v8get(f, "handle"); h != "" {
				from = "@" + h + " " + from
			}
		}
		kind := v8get(it, "kind")
		body := v8get(it, "body")
		if body == "" {
			body = v8get(it, "title")
		}
		line := fmt.Sprintf("%s %s from %s: %s", it["id"], kind, strings.TrimSpace(from), omniV8Trunc(body, 400))
		if ask, ok := it["ask"].(map[string]any); ok {
			line += fmt.Sprintf(" [ask %q, %s — answer with reply]", ask["title"], ask["status"])
		}
		if st := v8get(it, "status"); st != "" && kind == "request_update" {
			line += " [" + st + "] " + v8get(it, "result")
		}
		b.WriteString(line + "\n")
	}
	if c, ok := p["cursor"].(string); ok && c != "" {
		fmt.Fprintf(&b, "cursor: %s (pass it back to acknowledge)", c)
	}
	return strings.TrimRight(b.String(), "\n")
}

func omniV8SentText(p map[string]any) string {
	to := ""
	if t, ok := p["to"].(map[string]any); ok {
		to = v8get(t, "label")
	}
	line := fmt.Sprintf("Sent %s to %s", p["id"], to)
	if st := v8get(p, "status"); st != "" {
		line += " [" + st + "]"
	}
	if p["kind"] == "request" || p["ask"] != nil {
		line += "; await it with await {ids:[\"" + fmt.Sprint(p["id"]) + "\"]}"
	}
	return line
}

// omniV8StateText renders small state answers as key: value pairs.
func omniV8StateText(p map[string]any) string {
	keys := []string{"id", "state", "status", "to", "title", "session", "command_id", "await_id", "ask_id", "delivered", "closed", "already", "branch", "error", "result"}
	parts := []string{}
	for _, k := range keys {
		v, ok := p[k]
		if !ok || v == nil || fmt.Sprint(v) == "" {
			continue
		}
		switch x := v.(type) {
		case map[string]any:
			line := v8get(x, "ref", "label", "state")
			if sid := v8get(x, "session_id"); k == "session" && sid != "" {
				line = v8get(x, "session_id", "label", "state")
			}
			if line != "" {
				parts = append(parts, k+": "+line)
			}
			if k == "session" {
				for _, field := range []string{"session_id", "origin_session_id"} {
					if id := v8get(x, field); id != "" {
						parts = append(parts, field+": "+id)
					}
				}
			}
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %v", k, v))
	}
	if paths, ok := p["paths"].([]string); ok && len(paths) > 0 {
		parts = append(parts, "paths: "+strings.Join(paths, ", "))
	}
	return strings.Join(parts, "\n")
}

func omniV8AwaitText(p map[string]any) string {
	var b strings.Builder
	for _, r := range v8maps(p["ready"]) {
		fmt.Fprintf(&b, "READY %s %s [%s]", r["id"], v8get(r, "kind"), r["state"])
		s := v8get(r, "session_id")
		if s == "" {
			s = v8get(r, "session")
		}
		if s != "" {
			b.WriteString(" session " + s)
		}
		if session, ok := r["session_item"].(map[string]any); ok {
			if origin := v8get(session, "origin_session_id"); origin != "" {
				b.WriteString(" origin " + origin)
			}
		}
		if res := v8get(r, "result"); res != "" {
			b.WriteString(" result: " + res)
		}
		if e := v8get(r, "error"); e != "" {
			b.WriteString(" error: " + e)
		}
		b.WriteString("\n")
		for _, t := range v8maps(r["turns"]) {
			fmt.Fprintf(&b, "  %s: %s\n", t["role"], t["text"])
		}
	}
	if pending, ok := p["pending"].([]string); ok && len(pending) > 0 {
		b.WriteString("pending: " + strings.Join(pending, ", ") + "\n")
	}
	if n, ok := p["inbox"]; ok {
		fmt.Fprintf(&b, "inbox: %v unread", n)
		if p["inbox_new"] == true {
			b.WriteString(" (new items)")
		}
		b.WriteByte('\n')
	}
	if b.Len() == 0 {
		return "Nothing ready."
	}
	return strings.TrimRight(b.String(), "\n")
}

func omniV8SessionText(p map[string]any) string {
	var b strings.Builder
	if s, ok := p["session"].(map[string]any); ok {
		b.WriteString(v8session(s))
		if o := v8get(s, "owner"); o != "" {
			b.WriteString(" · owner " + o)
		}
		if br := v8get(s, "branch"); br != "" {
			b.WriteString(" · branch " + br)
		}
		b.WriteString("\n")
	}
	if pending, ok := p["pending"].(map[string]any); ok {
		fmt.Fprintf(&b, "transcript pending: await {ids:[%q]}\n", pending["await_id"])
	}
	if e := v8get(p, "error"); e != "" {
		b.WriteString("error: " + e + "\n")
	}
	for _, it := range v8maps(p["items"]) {
		if role := v8get(it, "role"); role != "" {
			fmt.Fprintf(&b, "%s: %s\n", role, it["text"])
			continue
		}
		text := v8get(it, "title", "body")
		fmt.Fprintf(&b, "%s %s %s %s\n", it["at"], it["kind"], v8get(it, "status"), omniV8Trunc(text, 300))
	}
	if next := p["next_cursor"]; next != nil {
		fmt.Fprintf(&b, "more: pass cursor %q", next)
	}
	return strings.TrimRight(b.String(), "\n")
}

func omniV8SearchText(p map[string]any) string {
	var b strings.Builder
	hits := v8maps(p["hits"])
	if len(hits) == 0 {
		return "No matches. Try fewer or different words, or in: all."
	}
	for _, h := range hits {
		fmt.Fprintf(&b, "%s %s %s", h["at"], h["kind"], h["id"])
		if pr := v8get(h, "project"); pr != "" {
			b.WriteString(" [" + pr + "]")
		}
		if f := v8get(h, "from"); f != "" {
			b.WriteString(" " + f)
		}
		b.WriteString(": " + fmt.Sprint(h["snippet"]) + "\n")
	}
	if p["more"] == true {
		b.WriteString("more: narrow with project_id, since or in")
	}
	return strings.TrimRight(b.String(), "\n")
}

func omniV8TaskText(p map[string]any) string {
	var b strings.Builder
	if e, ok := p["entry"].(map[string]any); ok {
		b.WriteString("Posted: " + v8board(e) + "\n")
	}
	if n, ok := p["released"]; ok {
		fmt.Fprintf(&b, "Released %v claim(s)\n", n)
	}
	for _, c := range v8maps(p["claims"]) {
		if _, isBoard := p["board"]; !isBoard {
			b.WriteString("Claimed: " + v8claim(c) + "\n")
		}
	}
	for _, o := range v8maps(p["overlaps"]) {
		if _, ok := o["with"]; ok {
			fmt.Fprintf(&b, "Overlap (shared): %s with %s by %s [%s] — they were told\n", o["area"], o["with"], o["by"], o["session"])
		} else {
			fmt.Fprintf(&b, "Overlap: %s ↔ %s\n", o["a"], o["b"])
		}
	}
	if board, ok := p["board"]; ok {
		if claims := v8maps(p["claims"]); len(claims) > 0 {
			b.WriteString("Claims:\n")
			for _, c := range claims {
				b.WriteString("  " + v8claim(c) + "\n")
			}
		}
		entries := v8maps(board)
		fmt.Fprintf(&b, "Board %v (latest %d):\n", p["project"], len(entries))
		for _, e := range entries {
			b.WriteString("  " + v8board(e) + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
