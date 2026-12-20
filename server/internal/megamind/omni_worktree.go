package megamind

import (
	"regexp"
	"strings"
)

// Keep this conservative ref subset in sync with mm's parser. In particular,
// no revision expressions, option-like names, or filesystem paths are accepted.
const omniWorktreeRefPattern = `^[A-Za-z0-9][A-Za-z0-9._/-]{0,254}$`

var omniWorktreeRef = regexp.MustCompile(omniWorktreeRefPattern)

// omniValidWorktreeBranch is a safe branch for a new worktree
// (start_session branch).
func omniValidWorktreeBranch(v any) bool {
	ref, ok := v.(string)
	if !ok || !omniWorktreeRef.MatchString(ref) || strings.Contains(ref, "..") || ref == "HEAD" {
		return false
	}
	for _, part := range strings.Split(ref, "/") {
		if part == "" || part[0] == '.' || strings.HasSuffix(part, ".lock") || strings.HasSuffix(part, ".") {
			return false
		}
	}
	return true
}
