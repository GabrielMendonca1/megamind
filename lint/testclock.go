package main

import (
	"cmp"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"regexp"
	"strings"
	"time"

	"golang.org/x/tools/go/analysis"
)

// testClock: a test waits for what it needs, not for a while. A pause that is
// long enough here is too short on a busy machine, and a limit on how long
// something took says how busy the machine was.
var testClock = &analysis.Analyzer{
	Name: "testclock",
	Doc:  "a test does not depend on the speed or the settings of the machine (// lint:testclock reason)",
	Run:  runTestClock,
}

func runTestClock(pass *analysis.Pass) (any, error) {
	report := reporterIn(pass, func(file string) bool {
		return strings.HasSuffix(file, "_test.go") && !strings.HasSuffix(file, "_bench_test.go")
	})
	for _, f := range pass.Files {
		windows := buildsOnWindows(pass, f)
		took := map[types.Object]bool{} // variables that hold how long something took
		ast.Inspect(f, func(n ast.Node) bool {
			if set, ok := n.(*ast.AssignStmt); ok && len(set.Lhs) == len(set.Rhs) {
				for i, v := range set.Rhs {
					call, ok := v.(*ast.CallExpr)
					if id, isID := set.Lhs[i].(*ast.Ident); ok && isID && isCall(pass, call, "time", "Since") {
						took[cmp.Or(pass.TypesInfo.Defs[id], pass.TypesInfo.Uses[id])] = true
					}
				}
			}
			return true
		})
		var stack []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			switch n := n.(type) {
			case *ast.CallExpr:
				switch {
				case isCall(pass, n, "time", "Sleep") && !inLoop(stack):
					report(n, "a pause is not a wait: wait in a loop, or on a channel, for what the test needs")
				case isCall(pass, n, "os", "Setenv"):
					report(n, "use t.Setenv: this stays set for the tests that follow")
				}
			case *ast.AssignStmt:
				for i, to := range n.Lhs {
					sel, ok := to.(*ast.SelectorExpr)
					if ok && len(n.Rhs) == len(n.Lhs) && lifetime.MatchString(sel.Sel.Name) && shortLife(pass, sel, n.Rhs[i]) {
						report(n, "on a busy machine %s is over before the test uses it: give it 10 s or more, or a clock the test moves", sel.Sel.Name)
					}
				}
			case *ast.BinaryExpr:
				held, _ := n.X.(*ast.Ident)
				if compares(n.Op) && (containsCall(pass, n.X, "time", "Since") || held != nil && took[pass.TypesInfo.Uses[held]]) && !inWait(stack) {
					report(n, "how long it took says how busy the machine is: check the order of events, or a clock the test moves")
				}
				if compares(n.Op) && windows && containsMethod(n, "Perm") && !mentions(stack, "GOOS") {
					report(n, "Windows has no permission bits: check runtime.GOOS, or build the test for Unix")
				}
			}
			return true
		})
	}
	return nil, nil
}

var lifetime = regexp.MustCompile(`(TTL|Lifetime|ExpiresIn)$`)

// shortLife says whether v is a life of 1 to 9 s that starts now, in whole
// seconds or as a duration.
func shortLife(pass *analysis.Pass, to, v ast.Expr) bool {
	value := pass.TypesInfo.Types[v].Value
	if value == nil || value.Kind() != constant.Int {
		return false
	}
	n, _ := constant.Int64Val(value)
	if t := pass.TypesInfo.TypeOf(to); t != nil && t.String() == "time.Duration" {
		return n > 0 && n < int64(10*time.Second)
	}
	return n > 0 && n < 10
}

func buildsOnWindows(pass *analysis.Pass, f *ast.File) bool {
	name := pass.Fset.Position(f.Pos()).Filename
	for _, c := range []string{"_unix_test.go", "_darwin_test.go", "_linux_test.go"} {
		if strings.HasSuffix(name, c) {
			return false
		}
	}
	for _, g := range f.Comments {
		for _, c := range g.List {
			if strings.HasPrefix(c.Text, "//go:build") && (strings.Contains(c.Text, "!windows") || strings.Contains(c.Text, "darwin") || strings.Contains(c.Text, "unix")) {
				return false
			}
		}
	}
	return strings.HasPrefix(pass.Pkg.Path(), "megamind/node") || strings.HasPrefix(pass.Pkg.Path(), "testclock") // only mm ships for Windows
}

func compares(op token.Token) bool {
	switch op {
	case token.LSS, token.GTR, token.LEQ, token.GEQ, token.EQL, token.NEQ:
		return true
	}
	return false
}

func isCall(pass *analysis.Pass, call *ast.CallExpr, pkg, name string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == pkg && fn.Name() == name
}

func containsCall(pass *analysis.Pass, e ast.Expr, pkg, name string) (found bool) {
	ast.Inspect(e, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && isCall(pass, call, pkg, name) {
			found = true
		}
		return !found
	})
	return found
}

func containsMethod(e ast.Expr, name string) (found bool) {
	ast.Inspect(e, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == name {
			found = true
		}
		return !found
	})
	return found
}

// inLoop says whether the last node is in a loop of the function it is in.
func inLoop(stack []ast.Node) bool {
	for i := len(stack) - 2; i >= 0; i-- {
		switch stack[i].(type) {
		case *ast.ForStmt, *ast.RangeStmt:
			return true
		case *ast.FuncLit, *ast.FuncDecl:
			return false
		}
	}
	return false
}

// inWait says whether the last node is in a loop that waits for something: one
// over a list or a channel does not.
func inWait(stack []ast.Node) bool {
	for i := len(stack) - 2; i >= 0; i-- {
		switch stack[i].(type) {
		case *ast.ForStmt:
			return true
		case *ast.RangeStmt, *ast.FuncLit, *ast.FuncDecl:
			return false
		}
	}
	return false
}

// mentions says whether a condition around the last node, or its function,
// reads name.
func mentions(stack []ast.Node, name string) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		var in ast.Node
		switch n := stack[i].(type) {
		case *ast.IfStmt:
			in = n.Cond
		case *ast.FuncDecl:
			in = n.Body
		default:
			continue
		}
		found := false
		ast.Inspect(in, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == name {
				found = true
			}
			return !found
		})
		if found {
			return true
		}
	}
	return false
}
