package main

import (
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// storeErr: an error of the database is not dropped. Dropped, a failed write
// read as done, a failed lookup as "no" or "nobody", and a failed cleanup as
// nothing to clean.
var storeErr = &analysis.Analyzer{
	Name: "storeerr",
	Doc:  "an error from the database is returned, logged or said to be harmless (// lint:storeerr reason)",
	Run:  runStoreErr,
}

var storePkgs = []string{"database/sql", "github.com/pocketbase/dbx", "github.com/pocketbase/pocketbase/core"}

// storeCall says whether e calls the database and returns an error last.
func storeCall(pass *analysis.Pass, e ast.Expr) (string, bool) {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok {
		return "", false
	}
	var name *ast.Ident
	switch f := ast.Unparen(call.Fun).(type) {
	case *ast.SelectorExpr:
		name = f.Sel
	case *ast.Ident:
		name = f
	default:
		return "", false
	}
	fn, ok := pass.TypesInfo.Uses[name].(*types.Func)
	if !ok || fn.Pkg() == nil || !hasPkg(storePkgs, fn.Pkg().Path()) && !takesStore(fn) {
		return "", false
	}
	res := fn.Type().(*types.Signature).Results()
	if res.Len() == 0 || !isError(res.At(res.Len()-1).Type()) {
		return "", false
	}
	switch fn.Name() {
	case "Close", "Rollback", "ResetBootstrapState", // nothing is left to do about them
		"RowsAffected", "UnmarshalJSONField": // these do not read the database
		return "", false
	}
	return fn.Name(), true
}

// takesStore says whether fn, of ours, is given the database to work on.
func takesStore(fn *types.Func) bool {
	for v := range fn.Type().(*types.Signature).Params().Variables() {
		t := v.Type()
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
		}
		if n, ok := t.(*types.Named); ok && n.Obj().Pkg() != nil && hasPkg(storePkgs, n.Obj().Pkg().Path()) {
			switch n.Obj().Name() {
			case "App", "DB", "Tx":
				return true
			}
		}
	}
	return false
}

func hasPkg(list []string, path string) bool {
	for _, p := range list {
		if path == p {
			return true
		}
	}
	return false
}

func isError(t types.Type) bool { return types.Identical(t, types.Universe.Lookup("error").Type()) }

// isFailure is an error or a type of this module that stands for one.
func isFailure(t types.Type) bool {
	if isError(t) {
		return true
	}
	p, ok := t.(*types.Pointer)
	if !ok {
		return false
	}
	n, ok := p.Elem().(*types.Named)
	return ok && strings.HasSuffix(strings.ToLower(n.Obj().Name()), "failure")
}

func runStoreErr(pass *analysis.Pass) (any, error) {
	report := reporter(pass)
	inspect(pass, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ExprStmt:
			if name, ok := storeCall(pass, n.X); ok {
				report(n, "the error of %s is dropped", name)
			}
		case *ast.AssignStmt:
			if len(n.Rhs) != 1 {
				return true
			}
			last, ok := n.Lhs[len(n.Lhs)-1].(*ast.Ident)
			if name, isStore := storeCall(pass, n.Rhs[0]); ok && isStore && last.Name == "_" {
				report(n, "the error of %s is dropped", name)
			}
		case *ast.FuncDecl:
			if n.Body != nil {
				swallowed(pass, n.Type, n.Body, report)
			}
		case *ast.FuncLit:
			swallowed(pass, n.Type, n.Body, report)
		}
		return true
	})
	return nil, nil
}

// swallowed finds "if err != nil { … return nil }" where err came from the
// database and the function has a way to say that it failed.
func swallowed(pass *analysis.Pass, ft *ast.FuncType, body *ast.BlockStmt, report func(ast.Node, string, ...any)) {
	if ft.Results == nil {
		return
	}
	results := 0
	for _, f := range ft.Results.List {
		results += max(1, len(f.Names))
	}
	if !isFailure(pass.TypesInfo.TypeOf(ft.Results.List[len(ft.Results.List)-1].Type)) {
		return
	}
	from := map[types.Object]string{} // error variable -> the call that set it last
	var walk func(ast.Node) bool
	walk = func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false // on its own
		case *ast.AssignStmt:
			if id, ok := n.Lhs[len(n.Lhs)-1].(*ast.Ident); ok && len(n.Rhs) == 1 {
				if obj := pass.TypesInfo.ObjectOf(id); obj != nil && isError(obj.Type()) {
					name, _ := storeCall(pass, n.Rhs[0])
					from[obj] = name
				}
			}
		case *ast.IfStmt:
			if n.Init != nil {
				ast.Inspect(n.Init, walk)
			}
			cmp, ok := ast.Unparen(n.Cond).(*ast.BinaryExpr)
			if ok && nonNil(cmp.Op) {
				id, isID := ast.Unparen(cmp.X).(*ast.Ident)
				if isID && isNil(pass, cmp.Y) {
					if name := from[pass.TypesInfo.ObjectOf(id)]; name != "" {
						checkReturn(pass, n.Body, id, name, results, report)
					}
				}
			}
		}
		return true
	}
	ast.Inspect(body, walk)
}

func isNil(pass *analysis.Pass, e ast.Expr) bool {
	tv, ok := pass.TypesInfo.Types[e]
	return ok && tv.IsNil()
}

func checkReturn(pass *analysis.Pass, body *ast.BlockStmt, id *ast.Ident, name string, results int, report func(ast.Node, string, ...any)) {
	if len(body.List) == 0 {
		return
	}
	ret, ok := body.List[len(body.List)-1].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != results || !isNil(pass, ret.Results[results-1]) {
		return
	}
	// Anything done with the error (a log, a test of its kind) counts.
	obj, used := pass.TypesInfo.ObjectOf(id), false
	ast.Inspect(body, func(n ast.Node) bool {
		if x, ok := n.(*ast.Ident); ok && pass.TypesInfo.ObjectOf(x) == obj {
			used = true
		}
		return !used
	})
	if !used {
		report(ret, "%s failed and this returns success", name)
	}
}
