package main

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

// keepAlive: what a Windows function gets by its address is kept alive after
// the call. The collector does not see an address given as a number, and the
// credentials of a person were read from memory it could have reused.
var keepAlive = &analysis.Analyzer{
	Name: "keepalive",
	Doc:  "a value whose address goes to a LazyProc or Proc is named in runtime.KeepAlive after the call (// lint:keepalive reason)",
	Run:  runKeepAlive,
}

func runKeepAlive(pass *analysis.Pass) (any, error) {
	report := reporter(pass)
	inspect(pass, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			return true
		}
		kept := map[types.Object]token.Pos{} // the last KeepAlive of each value
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && len(call.Args) == 1 && calls(pass, call, "runtime", "KeepAlive") {
				if o := root(pass, call.Args[0]); o != nil {
					kept[o] = max(kept[o], call.Pos())
				}
			}
			return true
		})
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !isProcCall(pass, call) {
				return true
			}
			for _, arg := range call.Args {
				if o := address(pass, arg); o != nil && kept[o] < call.End() {
					report(arg, "nothing keeps %s until this call returns: runtime.KeepAlive(%s) after it", o.Name(), o.Name())
				}
			}
			return true
		})
		return false
	})
	return nil, nil
}

func isProcCall(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Call" {
		return false
	}
	t := pass.TypesInfo.TypeOf(sel.X)
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := t.(*types.Named)
	return ok && (n.Obj().Name() == "LazyProc" || n.Obj().Name() == "Proc")
}

// address is x in uintptr(unsafe.Pointer(x)), and in &x or &x[0] there.
func address(pass *analysis.Pass, e ast.Expr) types.Object {
	for range 2 { // uintptr, then unsafe.Pointer
		call, ok := ast.Unparen(e).(*ast.CallExpr)
		if !ok || len(call.Args) != 1 || !pass.TypesInfo.Types[call.Fun].IsType() {
			return nil
		}
		e = call.Args[0]
	}
	return root(pass, e)
}

func root(pass *analysis.Pass, e ast.Expr) types.Object {
	for {
		switch x := ast.Unparen(e).(type) {
		case *ast.UnaryExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.SelectorExpr:
			e = x.X
		case *ast.Ident:
			return pass.TypesInfo.Uses[x]
		default:
			return nil
		}
	}
}
