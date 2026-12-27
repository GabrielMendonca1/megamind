package main

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

// bodyLimit: an answer from another server is read up to a limit. The body of a
// request has its limit in the handler every route goes through.
var bodyLimit = &analysis.Analyzer{
	Name: "bodylimit",
	Doc:  "an HTTP answer is read through http.MaxBytesReader or io.LimitReader (// lint:bodylimit reason)",
	Run:  runBodyLimit,
}

func runBodyLimit(pass *analysis.Pass) (any, error) {
	report := reporter(pass)
	inspect(pass, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			return true
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if len(n.Args) == 0 || !(calls(pass, n, "io", "ReadAll") || calls(pass, n, "encoding/json", "NewDecoder")) {
					return true
				}
				sel, ok := ast.Unparen(n.Args[0]).(*ast.SelectorExpr)
				if ok && sel.Sel.Name == "Body" && isAnswer(pass.TypesInfo.TypeOf(sel.X)) {
					report(n, "this answer is read without a limit")
				}
			}
			return true
		})
		return false
	})
	return nil, nil
}

func isAnswer(t types.Type) bool {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := t.(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "net/http" && n.Obj().Name() == "Response"
}

func calls(pass *analysis.Pass, e ast.Expr, pkg, name string) bool {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == pkg && fn.Name() == name
}
