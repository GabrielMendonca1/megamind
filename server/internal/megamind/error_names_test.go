//go:build testing

package megamind_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var snakeName = regexp.MustCompile(`\b[a-z]+(?:_[a-z0-9]+)+\b`)

var sentence = regexp.MustCompile(`(?s)^[A-Z][a-z\x27]* .*[.!?)]$`)

// An Agent does what an error says, so an error names only tools and arguments
// that the catalog has. One that is renamed leaves its old name in the texts.
func TestErrorsNameWhatExists(t *testing.T) {
	raw, err := os.ReadFile("mcp_catalog.json")
	require.NoError(t, err)
	var catalog any
	require.NoError(t, json.Unmarshal(raw, &catalog))
	known := map[string]bool{}
	var learn func(v any)
	learn = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			if name, ok := v["name"].(string); ok {
				known[name] = true
			}
			for key, inner := range v {
				if key == "properties" {
					for argument := range inner.(map[string]any) {
						known[argument] = true
					}
				}
				if key == "enum" {
					for _, value := range inner.([]any) {
						known[value.(string)] = true
					}
				}
				learn(inner)
			}
		case []any:
			for _, inner := range v {
				learn(inner)
			}
		}
	}
	learn(catalog)
	// Names that only programs send or read, never an Agent.
	for _, name := range []string{"origin_session_id", "space_id", "request_id", "next_cursor", "ops_v1"} {
		require.False(t, known[name], "%s is in the catalog: take it off this list", name)
		known[name] = true
	}
	known["request_approval"] = true                     // a tool of mm, in the sessions of a team
	for name, args := range megamind.HiveArgsForTest() { // those of the hive, which mm offers to its sessions alone
		known[name] = true
		for _, arg := range args {
			known[arg] = true
		}
	}
	require.True(t, known["send_message"] && known["reply_to"], "the catalog was read")

	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	seen := 0
	check := func(set *token.FileSet, at ast.Node, text string, field bool) {
		seen++
		names := snakeName.FindAllString(text, -1)
		if field {
			names = []string{text}
		}
		for _, name := range names {
			assert.True(t, known[name], "%s: the error names %q, which no tool of the catalog has: %s", set.Position(at.Pos()), name, text)
		}
	}
	literal := func(n ast.Expr) (string, bool) {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			text, err := strconv.Unquote(lit.Value)
			return text, err == nil
		}
		return "", false
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		set := token.NewFileSet()
		file, err := parser.ParseFile(set, name, nil, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BasicLit: // any sentence: errors, hints, descriptions
				if text, ok := literal(n); ok && sentence.MatchString(text) {
					check(set, n, text, false)
				}
			case *ast.CallExpr:
				fn, ok := n.Fun.(*ast.Ident)
				if ok && fn.Name == "omniFailField" {
					if text, ok := literal(n.Args[1]); ok {
						check(set, n, text, true)
					}
				}
			}
			return true
		})
	}
	require.Greater(t, seen, 50)
}
