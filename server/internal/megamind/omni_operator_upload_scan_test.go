//go:build testing

package megamind

import (
	"regexp/syntax"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestOmniOperatorUploadPatternsFitOverlap(t *testing.T) {
	expr, err := syntax.Parse(omniUploadCredential.String(), syntax.Perl)
	require.NoError(t, err)
	// Use the largest UTF-8 rune width even for ASCII classes, accounting
	// conservatively for Unicode case folding and negated classes.
	var maxBytes func(*syntax.Regexp) int
	maxBytes = func(r *syntax.Regexp) int {
		switch r.Op {
		case syntax.OpEmptyMatch, syntax.OpWordBoundary, syntax.OpNoWordBoundary, syntax.OpBeginText, syntax.OpEndText:
			return 0
		case syntax.OpLiteral:
			return utf8.UTFMax * len(r.Rune)
		case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
			return utf8.UTFMax
		case syntax.OpCapture, syntax.OpQuest:
			return maxBytes(r.Sub[0])
		case syntax.OpRepeat:
			require.GreaterOrEqual(t, r.Max, 0, "unbounded secret pattern")
			return r.Max * maxBytes(r.Sub[0])
		case syntax.OpConcat, syntax.OpAlternate:
			n := 0
			for _, sub := range r.Sub {
				m := maxBytes(sub)
				if r.Op == syntax.OpConcat {
					n += m
				} else {
					n = max(n, m)
				}
			}
			return n
		default:
			t.Fatalf("unbounded or unaccounted secret pattern operator: %s", r.Op)
			return 0
		}
	}
	require.LessOrEqual(t, 3*max(maxBytes(expr), omniUploadLiteralLimit)+utf8.UTFMax, omniUploadSecretOverlap)
}
