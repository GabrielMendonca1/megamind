package mcp

import (
	"encoding/json"

	"megamind/node/internal/labels"
)

// withLabels adds mm's ready label line to every item of a hub read page
// (text JSON and structuredContent), next to the hub's raw fields.
func withLabels(reply Reply, company string) Reply {
	if len(reply.Result) == 0 {
		return reply
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(reply.Result, &result) != nil {
		return reply
	}
	label := func(b []byte) ([]byte, bool) {
		var page map[string]any
		if json.Unmarshal(b, &page) != nil {
			return nil, false
		}
		items, _ := page["items"].([]any)
		if len(items) == 0 {
			return nil, false
		}
		for _, it := range items {
			if m, ok := it.(map[string]any); ok {
				if l, _, ok := labels.Hub(m, company); ok {
					m["label"] = l
				}
			}
		}
		out, err := json.Marshal(page)
		return out, err == nil
	}
	changed := false
	if sc, ok := result["structuredContent"]; ok {
		if out, ok := label(sc); ok {
			result["structuredContent"], changed = out, true
		}
	}
	var content []map[string]any
	if json.Unmarshal(result["content"], &content) == nil {
		for _, c := range content {
			if text, _ := c["text"].(string); c["type"] == "text" && text != "" {
				if out, ok := label([]byte(text)); ok {
					c["text"], changed = string(out), true
				}
			}
		}
		if changed {
			result["content"], _ = json.Marshal(content)
		}
	}
	if !changed {
		return reply
	}
	reply.Result, _ = json.Marshal(result)
	return reply
}
