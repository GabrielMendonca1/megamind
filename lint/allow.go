package main

import (
	"go/ast"
	"go/token"
	"regexp"
	"strings"

	"golang.org/x/tools/go/analysis"
)

var allowed = regexp.MustCompile(`^//\s*lint:([a-z]+)\s+\S+\s+\S+`)

// reporter reports at a node unless a comment there says why not. Tests are
// not checked: they break things on purpose.
func reporter(pass *analysis.Pass) func(ast.Node, string, ...any) {
	return reporterIn(pass, func(file string) bool { return !strings.HasSuffix(file, "_test.go") })
}

func reporterIn(pass *analysis.Pass, checked func(file string) bool) func(ast.Node, string, ...any) {
	type line struct {
		file string
		n    int
	}
	said := map[line]bool{}
	for _, f := range pass.Files {
		for _, group := range f.Comments {
			for _, c := range group.List {
				if m := allowed.FindStringSubmatch(c.Text); m != nil && m[1] == pass.Analyzer.Name {
					end := pass.Fset.Position(group.End())
					said[line{end.Filename, end.Line}], said[line{end.Filename, end.Line + 1}] = true, true
				}
			}
		}
	}
	return func(n ast.Node, format string, args ...any) {
		at := pass.Fset.Position(n.Pos())
		if !checked(at.Filename) || said[line{at.Filename, at.Line}] {
			return
		}
		pass.Reportf(n.Pos(), format, args...)
	}
}

func inspect(pass *analysis.Pass, visit func(ast.Node) bool) {
	for _, f := range pass.Files {
		ast.Inspect(f, visit)
	}
}

func nonNil(op token.Token) bool { return op == token.NEQ }
