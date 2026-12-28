package mcp

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

// validate checks the arguments against the schema this caller was listed,
// before any local or hub call: unknown keys, missing keys and wrong types
// fail with the name of the key.
func validate(schema object, args map[string]json.RawMessage) Reply {
	props, _ := schema["properties"].(map[string]any)
	keys := slices.Sorted(maps.Keys(args))
	for _, k := range keys {
		if props[k] == nil {
			hint := "Remove " + k + "."
			if k == "session_id" || k == "from_session_id" || k == "to_session_id" {
				hint = "Remove " + k + ": this connection is your session; address others with to or session."
			}
			return invalid(k, "Unknown argument "+k+".", "one of: "+strings.Join(slices.Sorted(maps.Keys(props)), ", "), hint)
		}
	}
	required, _ := schema["required"].([]any)
	for _, r := range required {
		if k, _ := r.(string); args[k] == nil || string(args[k]) == "null" {
			return invalid(k, "Missing "+k+".", expectedOf(props[k]), "Add "+k+".")
		}
	}
	for _, k := range keys {
		var v any
		if json.Unmarshal(args[k], &v) != nil {
			return invalid(k, "Invalid "+k+".", expectedOf(props[k]), "Fix "+k+".")
		}
		if problem := schemaProblem(asObject(props[k]), v); problem != "" {
			return invalid(k, "Invalid "+k+": "+problem+".", expectedOf(props[k]), "Fix "+k+".")
		}
	}
	return Reply{}
}

func invalid(field, message, expected, hint string) Reply {
	return toolError("invalid_request", message, object{"field": field, "expected": expected, "hint": hint})
}

func asObject(v any) object { m, _ := v.(map[string]any); return m }

func expectedOf(v any) string {
	schema := asObject(v)
	if enum, ok := schema["enum"].([]any); ok {
		values := []string{}
		for _, e := range enum {
			values = append(values, fmt.Sprint(e))
		}
		return "one of: " + strings.Join(values, ", ")
	}
	t, _ := schema["type"].(string)
	if t == "integer" {
		return fmt.Sprintf("integer %v to %v", schema["minimum"], schema["maximum"])
	}
	return t
}

// schemaProblem validates the JSON Schema subset the catalog uses.
func schemaProblem(schema object, v any) string {
	if schema == nil {
		return "not allowed"
	}
	// outside says how n breaks the limits the schema has under low and high.
	outside := func(n float64, low, high, under, over string) string {
		if limit, ok := schema[low].(float64); ok && n < limit {
			return fmt.Sprintf(under, limit)
		}
		if limit, ok := schema[high].(float64); ok && n > limit {
			return fmt.Sprintf(over, limit)
		}
		return ""
	}
	switch schema["type"] {
	case "string":
		s, ok := v.(string)
		if !ok {
			return "expected a string"
		}
		if p := outside(float64(utf8.RuneCountInString(s)), "minLength", "maxLength", "shorter than %v characters", "longer than %v characters"); p != "" {
			return p
		}
	case "integer", "number":
		f, ok := v.(float64)
		if !ok && schema["type"] == "number" {
			return "expected a number"
		}
		if !ok || schema["type"] == "integer" && f != math.Trunc(f) {
			return "expected an integer"
		}
		if p := outside(f, "minimum", "maximum", "below %v", "above %v"); p != "" {
			return p
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return "expected true or false"
		}
	case "array":
		list, ok := v.([]any)
		if !ok {
			return "expected an array"
		}
		if p := outside(float64(len(list)), "minItems", "maxItems", "fewer than %v items", "more than %v items"); p != "" {
			return p
		}
		for _, item := range list {
			if p := schemaProblem(asObject(schema["items"]), item); p != "" {
				return "item " + p
			}
		}
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			return "expected an object"
		}
		props := asObject(schema["properties"])
		for k, value := range m {
			if p := schemaProblem(asObject(props[k]), value); p != "" {
				return k + " " + p
			}
		}
		required, _ := schema["required"].([]any)
		for _, r := range required {
			if k, _ := r.(string); m[k] == nil {
				return "missing " + k
			}
		}
	}
	if enum, ok := schema["enum"].([]any); ok && !slices.Contains(enum, v) {
		return "not one of the allowed values"
	}
	return ""
}

// outputCap bounds every answer to a model (characters of JSON).
const outputCap = 16000

// internalKeys are fields no model needs.
var internalKeys = map[string]bool{"collectionId": true, "collectionName": true, "expand": true, "request_id": true, "notified_status": true, "notified_at": true, "previous_request_id": true}

// strip drops nulls, empty strings, lists and objects and internal fields.
func strip(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, value := range t {
			if internalKeys[k] {
				continue
			}
			if s := strip(value); !empty(s) {
				out[k] = s
			}
		}
		return out
	case []any:
		out := []any{}
		for _, value := range t {
			if s := strip(value); !empty(s) {
				out = append(out, s)
			}
		}
		return out
	}
	return v
}

// stripTop strips like strip but keeps empty lists at the top level: an
// empty "items" says that nothing is there.
func stripTop(payload any) any {
	m, ok := payload.(map[string]any)
	if !ok {
		return strip(payload)
	}
	out := strip(m).(map[string]any)
	for k, v := range m {
		if l, ok := v.([]any); ok && len(l) == 0 && !internalKeys[k] {
			out[k] = []any{}
		}
	}
	return out
}

func empty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	}
	return false
}

// fit renders a payload for a model within limit characters: stripped, long
// texts cut, then the longest list shortened with a note. Nothing is cut
// without saying so.
func fit(payload any, limit int) string {
	v := stripTop(payload)
	b, _ := json.Marshal(v)
	if len(b) <= limit {
		return string(b)
	}
	for _, keep := range []int{2000, 500} {
		v = cutStrings(v, keep)
		if b, _ = json.Marshal(v); len(b) <= limit {
			return string(b)
		}
	}
	if m, ok := v.(map[string]any); ok {
		totals := map[string]int{}
		for len(b) > limit {
			key := longestList(m)
			list, _ := m[key].([]any)
			if len(list) <= 1 {
				break
			}
			if totals[key] == 0 {
				totals[key] = len(list)
			}
			m[key] = list[:max(1, len(list)*3/4)]
			m["truncated"] = fmt.Sprintf("showing %d of %d %s; narrow the request or page with its cursor", len(m[key].([]any)), totals[key], key)
			b, _ = json.Marshal(m)
		}
	}
	if len(b) <= limit {
		return string(b)
	}
	cut := string(b[:limit])
	for !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + fmt.Sprintf("\n[truncated: %d of %d characters shown; narrow the request]", limit, len(b))
}

func longestList(m map[string]any) string {
	key, n := "", -1
	for k, v := range m {
		if l, ok := v.([]any); ok && len(l) > n {
			key, n = k, len(l)
		}
	}
	return key
}

func cutStrings(v any, keep int) any {
	switch t := v.(type) {
	case map[string]any:
		for k, value := range t {
			t[k] = cutStrings(value, keep)
		}
	case []any:
		for i, value := range t {
			t[i] = cutStrings(value, keep)
		}
	case string:
		if r := []rune(t); len(r) > keep {
			return string(r[:keep]) + fmt.Sprintf("…[+%d characters]", len(r)-keep)
		}
	}
	return v
}
