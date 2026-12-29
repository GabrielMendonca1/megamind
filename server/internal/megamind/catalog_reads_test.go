//go:build testing

package megamind_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func literalOf(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	text, err := strconv.Unquote(lit.Value)
	return text, err == nil
}

// An argument in the catalog is one the tool reads: an Agent that fills in one
// that nobody reads believes that it did something. It follows the arguments
// of each tool through the functions they are given to.
func TestCatalogArgumentsAreRead(t *testing.T) {
	names, err := filepath.Glob("*.go")
	require.NoError(t, err)
	functions, handlers := map[string]*ast.FuncDecl{}, map[string][]ast.Expr{}
	waits := map[string]string{}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				if n.Recv == nil {
					functions[n.Name.Name] = n
				}
			case *ast.KeyValueExpr: // "tool": {run: f, follow: g, waits: "x"}
				key, ok := literalOf(n.Key)
				entry, isEntry := n.Value.(*ast.CompositeLit)
				if !ok || !isEntry {
					return true
				}
				for _, e := range entry.Elts {
					if field, ok := e.(*ast.KeyValueExpr); ok {
						switch name, _ := field.Key.(*ast.Ident); {
						case name == nil:
						case name.Name == "run" || name.Name == "follow":
							handlers[key] = append(handlers[key], field.Value)
						case name.Name == "waits":
							waits[key], _ = literalOf(field.Value)
						}
					}
				}
			}
			return true
		})
	}
	// reads collects the names read from the parameter at of a function.
	var reads func(fn *ast.FuncDecl, at int, seen map[string]bool, out map[string]bool)
	reads = func(fn *ast.FuncDecl, at int, seen map[string]bool, out map[string]bool) {
		if fn == nil || fn.Body == nil || seen[fn.Name.Name+strconv.Itoa(at)] {
			return
		}
		seen[fn.Name.Name+strconv.Itoa(at)] = true
		var parameters []string
		for _, field := range fn.Type.Params.List {
			for _, name := range field.Names {
				parameters = append(parameters, name.Name)
			}
		}
		if at >= len(parameters) {
			return
		}
		arguments := parameters[at]
		is := func(e ast.Expr) bool { id, ok := e.(*ast.Ident); return ok && id.Name == arguments }
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.IndexExpr:
				if name, ok := literalOf(n.Index); ok && is(n.X) {
					out[name] = true
				}
			case *ast.RangeStmt: // for _, k := range []string{"x", "y"} { a[k] }
				if list, ok := n.X.(*ast.CompositeLit); ok {
					for _, e := range list.Elts {
						if name, ok := literalOf(e); ok {
							out[name] = true
						}
					}
				}
			case *ast.CallExpr:
				for i, given := range n.Args {
					if !is(given) {
						continue
					}
					for _, other := range n.Args { // omniArgString(a, "to"), omniMCPPick(a, "x", "y")
						if name, ok := literalOf(other); ok {
							out[name] = true
						}
					}
					if f, ok := n.Fun.(*ast.Ident); ok {
						reads(functions[f.Name], i, seen, out)
					}
				}
			}
			return true
		})
	}
	raw, err := os.ReadFile("mcp_catalog.json")
	require.NoError(t, err)
	var catalog struct {
		Tools []struct {
			Name        string
			Serves      []string
			MMProps     []string `json:"mm_props"`
			InputSchema struct{ Properties map[string]any }
		}
	}
	require.NoError(t, json.Unmarshal(raw, &catalog))
	checked := 0
	for _, tool := range catalog.Tools {
		run := handlers[tool.Name]
		if !slices.Contains(tool.Serves, "company") {
			assert.Empty(t, run, "local tool %s must have no server handler", tool.Name)
			continue
		}
		if !assert.NotEmpty(t, run, "%s has no handler", tool.Name) {
			continue
		}
		out := map[string]bool{waits[tool.Name]: true}
		ast.Inspect(functions["omniMCPCall"], func(n ast.Node) bool { // what every tool has
			if at, ok := n.(*ast.IndexExpr); ok {
				if name, ok := literalOf(at.Index); ok {
					out[name] = true
				}
			}
			return true
		})
		for _, h := range run {
			if id, ok := h.(*ast.Ident); ok {
				reads(functions[id.Name], 1, map[string]bool{}, out)
			}
		}
		for argument := range tool.InputSchema.Properties {
			if slices.Contains(tool.MMProps, argument) {
				continue
			}
			checked++
			assert.True(t, out[argument], "%s has the argument %s, and nothing reads it", tool.Name, argument)
		}
	}
	require.Greater(t, checked, 40)
}
