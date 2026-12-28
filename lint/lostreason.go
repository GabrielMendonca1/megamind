package main

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

// lostReason: "ok = f() == nil" forgets why f failed, and the caller then
// says something else: a stop that took too long was "not found".
var lostReason = &analysis.Analyzer{
	Name: "lostreason",
	Doc:  "an error is not turned into a bool where it is returned (// lint:lostreason reason)",
	Run:  runLostReason,
}

func runLostReason(pass *analysis.Pass) (any, error) {
	report := reporter(pass)
	check := func(e ast.Expr) {
		b, ok := ast.Unparen(e).(*ast.BinaryExpr)
		if !ok || b.Op != token.EQL && b.Op != token.NEQ {
			return
		}
		call, ok := ast.Unparen(b.X).(*ast.CallExpr)
		if !ok {
			return
		}
		if sel, isSel := ast.Unparen(call.Fun).(*ast.SelectorExpr); isSel && sel.Sel.Name == "Err" {
			return // of a context: the reason stays there
		}
		if pass.TypesInfo.Types[b.Y].IsNil() && types.Identical(pass.TypesInfo.TypeOf(call), types.Universe.Lookup("error").Type()) {
			report(e, "why this failed is lost here: keep the error and return or log it")
		}
	}
	inspect(pass, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, e := range n.Rhs {
				check(e)
			}
		case *ast.ReturnStmt:
			for _, e := range n.Results {
				check(e)
			}
		}
		return true
	})
	return nil, nil
}
