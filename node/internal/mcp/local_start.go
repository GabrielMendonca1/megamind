package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
)

const localStartNote = " With cwd (any absolute folder on this computer, registered or not) and no project_id or device, mm starts it here without the hub; worktree then makes a fresh Git worktree of that folder's repository."

func localSessionStartTool() object {
	return tool("session_start", "Start an agent session in a folder of this computer (cwd), or in a company project through its hub (project_id), optionally in a fresh worktree with a first prompt."+localStartNote, object{
		"session_id": str("UUID of your session opened with mm"),
		"cwd":        str("Absolute folder on this computer"),
		"project_id": str("Company project id (goes through the hub)"),
		"company":    str("Company slug for project_id; defaults to your session's company"),
		"harness":    object{"type": "string", "enum": []string{"pi", "claude", "codex"}, "description": "Default pi; only pi starts locally without the desktop app"},
		"prompt":     str("First instruction"),
		"title":      str("Session title"),
		"worktree":   object{"description": "true or {branch?, base?}: start in a fresh Git worktree"},
		"wait_s":     object{"type": "integer", "minimum": 0, "maximum": 50, "description": "Seconds to wait for the child session (default 20 locally)"},
	}, "session_id")
}

// withLocalSessionStart lists session_start even without a hub, and tells a
// client of the hub's version that cwd starts locally.
func withLocalSessionStart(tools []object, hubListed bool) []object {
	for _, t := range tools {
		if t["name"] == "session_start" {
			if d, ok := t["description"].(string); ok && !strings.Contains(d, localStartNote) {
				t["description"] = d + localStartNote
			}
			return tools
		}
	}
	return append(tools, localSessionStartTool())
}

func (s *Server) startLocal(ctx context.Context, a map[string]json.RawMessage) Reply {
	body := object{"from_session_id": arg(a, "session_id"), "cwd": arg(a, "cwd")}
	for _, k := range []string{"harness", "prompt", "title", "worktree", "wait_s"} {
		if v, ok := a[k]; ok && string(v) != "null" {
			body[k] = v
		}
	}
	if h := arg(a, "harness"); h != "" {
		body["harness"] = h
	}
	if _, ok := s.session(ctx, arg(a, "session_id")); !ok {
		return unknownSession()
	}
	result, err := s.Local.do(ctx, http.MethodPost, "/v1/local/sessions/start", raw(body), "")
	if err != nil {
		return localFailure(err)
	}
	return toolResult(result)
}
