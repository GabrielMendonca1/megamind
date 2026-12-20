//go:build testing

package megamind_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Helpers for the tests ported from the old tool names onto the one tree
// (contract/mcp-tools.json). Every call goes through a.tool: the caller
// session in _meta, the whole payload.

// inbox reads the session's inbox page; nothing is marked delivered.
func (a *omniTestAPI) inbox(t *testing.T, token, session string) map[string]any {
	t.Helper()
	return a.tool(t, token, "read_inbox", map[string]any{"session_id": session})
}

// receipt hands back a page's cursor: that page is marked delivered, and the
// next page is returned.
func (a *omniTestAPI) receipt(t *testing.T, token, session string, page map[string]any) map[string]any {
	t.Helper()
	cursor, _ := page["cursor"].(string)
	require.NotEmpty(t, cursor, "page without a cursor: %v", page)
	return a.tool(t, token, "read_inbox", map[string]any{"session_id": session, "cursor": cursor})
}

// take reads the page and marks it delivered; it returns the page's items.
func (a *omniTestAPI) take(t *testing.T, token, session string) []map[string]any {
	t.Helper()
	page := a.inbox(t, token, session)
	out := pageItems(page)
	if len(out) > 0 {
		a.receipt(t, token, session, page)
	}
	return out
}

func pageItems(page map[string]any) []map[string]any {
	out := []map[string]any{}
	list, _ := page["items"].([]any)
	for _, raw := range list {
		out = append(out, raw.(map[string]any))
	}
	return out
}

// send is send_message for session (request_id, when set, rides in _meta).
func (a *omniTestAPI) send(t *testing.T, token, session string, args map[string]any) map[string]any {
	t.Helper()
	call := map[string]any{"session_id": session}
	for k, v := range args {
		call[k] = v
	}
	return a.tool(t, token, "send_message", call)
}

func (a *omniTestAPI) sendError(t *testing.T, token, session string, args map[string]any) string {
	t.Helper()
	call := map[string]any{"session_id": session}
	for k, v := range args {
		call[k] = v
	}
	return a.toolError(t, token, "send_message", call)
}

// delegate is delegate_task from session.
func (a *omniTestAPI) delegate(t *testing.T, token, session string, args map[string]any) map[string]any {
	t.Helper()
	call := map[string]any{"session_id": session}
	for k, v := range args {
		call[k] = v
	}
	return a.tool(t, token, "delegate_task", call)
}

// woke lists the session ids a send woke.
func woke(sent map[string]any) []string {
	out := []string{}
	list, _ := sent["woke"].([]any)
	for _, raw := range list {
		out = append(out, raw.(map[string]any)["session_id"].(string))
	}
	return out
}

// itemBodies lists the bodies of a page.
func itemBodies(items []map[string]any) []string {
	out := []string{}
	for _, item := range items {
		body, _ := item["body"].(string)
		out = append(out, body)
	}
	return out
}
