package main

import (
	"encoding/json"
	"strings"
)

// The hub publishes input schemas but not output schemas. Keep the ID field
// convention and named aliases from the hub contract in one place.
func idField(key string) bool {
	if key == "id" || key == "ids" || strings.HasSuffix(key, "_id") || strings.HasSuffix(key, "_ids") {
		return true
	}
	switch key {
	case "project", "reply_to", "related_request", "from_session", "to_session", "author_session", "handled_by_session", "from_device", "to_device", "from_owner", "to_owner", "handled_by", "member_a", "member_b",
		// v7 references: rooms, threads, Task claims and reply targets.
		"room", "thread", "reply_ref", "session", "claim_session":
		return true
	}
	return false
}
func addressField(key string) bool {
	return key == "to" || key == "with" || key == "channel"
}
func nativeAddress(value string) bool {
	return strings.HasPrefix(value, "actor:pb:") || strings.HasPrefix(value, "device:") || strings.HasPrefix(value, "dm:")
}

// Hub-typed IDs and addresses (v7 refs session:/direct:/request:/chat:, and
// actor:/device:/dm: addresses). Their kind is never a company prefix, and a
// company may not use one of these names (see loadConfig).
var typedKinds = map[string]bool{"session": true, "direct": true, "request": true, "chat": true, "actor": true, "device": true, "dm": true}

func typedID(value string) bool {
	kind, rest, ok := strings.Cut(value, ":")
	return ok && rest != "" && typedKinds[kind]
}

func splitID(value string, address bool) (string, string) {
	// who returns empresa:id. Accept it directly after the session: type
	// as well as the original empresa:session:id spelling.
	if rest, ok := strings.CutPrefix(value, "session:"); address && ok {
		if company, id := splitID(rest, false); company != "" {
			return company, "session:" + id
		}
	}
	if (address && nativeAddress(value)) || typedID(value) {
		return "", value
	}
	prefix, suffix, ok := strings.Cut(value, ":")
	if !ok || !companyID.MatchString(prefix) || suffix == "" {
		return "", value
	}
	return prefix, suffix
}

// Traverse JSON objects and arrays, not serialized strings or free text. The
// schema's property definitions keep arbitrary map keys from becoming IDs.
// For the known hub tools, the gateway's named fields above are the contract.
func rewriteArgs(args map[string]any, schema map[string]any, rewrite func(string, bool) (string, error)) error {
	return walkIDs(args, schema, "", rewrite)
}
func walkIDs(value any, schema map[string]any, field string, rewrite func(string, bool) (string, error)) error {
	props := schemaProperties(schema)
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			if props != nil {
				if _, ok := props[key]; !ok {
					continue
				}
			}
			child, _ := props[key].(map[string]any)
			switch x := item.(type) {
			case string:
				if idField(key) || addressField(key) {
					mapped, err := rewrite(x, addressField(key))
					if err != nil {
						return err
					}
					v[key] = mapped
				}
			default:
				if err := walkIDs(item, child, key, rewrite); err != nil {
					return err
				}
			}
		}
	case []any:
		child, _ := schema["items"].(map[string]any)
		for i, item := range v {
			if x, ok := item.(string); ok && idField(field) {
				mapped, err := rewrite(x, false)
				if err != nil {
					return err
				}
				v[i] = mapped
			} else if err := walkIDs(item, child, "", rewrite); err != nil {
				return err
			}
		}
	}
	return nil
}

// v6's nested time_report fields include anchored hub-side ID patterns.
// Advertise the accepted broker-side prefix as well as the original pattern.
func describeIDPatterns(schema map[string]any, field string) {
	if pattern, ok := schema["pattern"].(string); ok && idField(field) && strings.HasPrefix(pattern, "^") && strings.HasSuffix(pattern, "$") {
		schema["pattern"] = "^(?:[a-z][a-z0-9_-]{0,31}:)?(?:" + pattern[1:len(pattern)-1] + ")$"
	}
	for key, raw := range schemaProperties(schema) {
		if child, ok := raw.(map[string]any); ok {
			describeIDPatterns(child, key)
		}
	}
	if child, ok := schema["items"].(map[string]any); ok {
		describeIDPatterns(child, field)
	}
}

func prefixIDs(value any, id string) {
	_ = walkIDs(value, nil, "", func(raw string, address bool) (string, error) {
		if raw == "" {
			return raw, nil
		}
		if address && (strings.HasPrefix(raw, "@") || strings.HasPrefix(raw, "#")) {
			return raw, nil
		}
		return id + ":" + raw, nil
	})
}

func rewriteResult(raw json.RawMessage, id string, supplied bool) any {
	var result map[string]any
	if decodeValue(raw, &result) != nil {
		return raw
	}
	if result["isError"] == true {
		if problem, ok := readHubToolError(result, ""); ok {
			problem.Message += sessionHint(problem.Code, supplied)
			// Preserve the hub error envelope for single-hub clients, not the
			// raw content blocks or any extra fields.
			encoded, _ := json.Marshal(map[string]hubToolError{"error": problem})
			return textResult(string(encoded), true)
		}
		return textResult(hubToolFailure, true)
	}
	if structured, ok := result["structuredContent"]; ok {
		prefixIDs(structured, id)
	}
	if content, ok := result["content"].([]any); ok {
		for _, part := range content {
			block, _ := part.(map[string]any)
			text, _ := block["text"].(string)
			if block["type"] != "text" {
				continue
			}
			var value any
			if decodeValue([]byte(text), &value) != nil {
				continue
			}
			switch value.(type) {
			case []any, map[string]any:
				prefixIDs(value, id)
				if encoded, err := json.Marshal(value); err == nil {
					block["text"] = string(encoded)
				}
			}
		}
	}
	return result
}
