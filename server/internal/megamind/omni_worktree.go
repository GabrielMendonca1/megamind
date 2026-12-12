package megamind

import (
	"regexp"
	"strings"
)

// Keep this conservative ref subset in sync with mm's parser. In particular,
// no revision expressions, option-like names, or filesystem paths are accepted.
const omniWorktreeRefPattern = `^[A-Za-z0-9][A-Za-z0-9._/-]{0,254}$`

var omniWorktreeRef = regexp.MustCompile(omniWorktreeRefPattern)

func omniValidWorktree(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	fields, ok := v.(map[string]any)
	if !ok {
		return false
	}
	for key, value := range fields {
		ref, ok := value.(string)
		if (key != "branch" && key != "base") || !ok || !omniWorktreeRef.MatchString(ref) || strings.Contains(ref, "..") || (key == "branch" && ref == "HEAD") {
			return false
		}
		for _, part := range strings.Split(ref, "/") {
			if part == "" || part[0] == '.' || strings.HasSuffix(part, ".lock") || strings.HasSuffix(part, ".") {
				return false
			}
		}
	}
	return true
}

func omniWorktreeSchema() map[string]any {
	ref := func(desc string) map[string]any {
		return map[string]any{"type": "string", "description": desc, "pattern": omniWorktreeRefPattern}
	}
	return map[string]any{"description": "Fresh worktree in the mapped project; true uses an automatic branch and HEAD.", "oneOf": []any{
		map[string]any{"type": "boolean", "const": true},
		map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
			"branch": ref("New branch name"), "base": ref("Existing ref or commit hash (default HEAD)"),
		}},
	}}
}
