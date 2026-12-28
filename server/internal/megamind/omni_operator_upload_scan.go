package megamind

import (
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
)

const (
	omniUploadLiteralLimit = 8192
	// Allow one percent-encoding layer and boundary context. The regression
	// test checks that all regex alternatives fit within the decoded budget.
	omniUploadSecretOverlap = 3*omniUploadLiteralLimit + 4
)

// Streaming-safe detectors: bound the header/credential components; token
// and sensitive-query prefixes need not inspect the rest of the value.
var omniUploadCredential = regexp.MustCompile(`(?i)-----BEGIN [A-Z ]{0,64}PRIVATE KEY-----|\b(?:gh[pousr]_[A-Za-z0-9_]{30}|github_pat_[A-Za-z0-9_]{30}|AKIA[A-Z0-9]{16}\b|sk-(?:proj-)?[A-Za-z0-9_-]{20}|xox[baprs]-[A-Za-z0-9-]{12}|eyJ[A-Za-z0-9_-]{1,1000}\.eyJ[A-Za-z0-9_-]{1,1000}\.[A-Za-z0-9_-]{12})|\b(?:https?|ssh)://[^/\s:]{1,256}:[^/\s@]{1,256}@|[?&](?:access_token|auth|client_secret|credential|key|password|secret|signature|token|x-amz-signature)=[^&#\s]`)

var omniUploadPercentByte = regexp.MustCompile(`%[0-9a-fA-F]{2}`)

type omniUploadScanner struct {
	literals []string
	invalid  bool
}

func newOmniUploadScanner() omniUploadScanner {
	var scanner omniUploadScanner
	for value := range strings.SplitSeq(os.Getenv("MEGAMIND_SECRET_VALUES"), "\n") {
		if len(value) > omniUploadLiteralLimit {
			// Fail closed instead of silently skipping an oversized literal.
			scanner.invalid = true
			break
		}
		if value != "" {
			scanner.literals = append(scanner.literals, value)
		}
	}
	return scanner
}

func (s omniUploadScanner) matches(text string) bool {
	match := func(text string) bool {
		return omniUploadCredential.MatchString(text) || slices.ContainsFunc(s.literals, func(value string) bool {
			return strings.Contains(text, value)
		})
	}
	if s.invalid || match(text) {
		return true
	}
	if !strings.Contains(text, "%") {
		return false
	}
	// A malformed percent escape elsewhere in the window must not suppress
	// valid encodings, including when the overlap starts within an escape.
	decoded := omniUploadPercentByte.ReplaceAllStringFunc(text, func(escape string) string {
		value, _ := url.PathUnescape(escape)
		return value
	})
	return decoded != text && match(decoded)
}
