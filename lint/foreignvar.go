package main

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

// foreignVar: a variable of a package is set by that package, or by main
// before it starts anything. Hooks set later raced with the daemon that was
// already answering, and the first answers went without them.
var foreignVar = &analysis.Analyzer{
	Name: "foreignvar",
	Doc:  "a variable of another package of ours is set only in func main; elsewhere call a function of its package (// lint:foreignvar reason)",
	Run:  runForeignVar,
}

func runForeignVar(pass *analysis.Pass) (any, error) {
	report := reporter(pass)
	inspect(pass, func(n ast.Node) bool {
		if fn, ok := n.(*ast.FuncDecl); ok {
			return fn.Recv != nil || pass.Pkg.Name() != "main" || fn.Name.Name != "main"
		}
		set, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, to := range set.Lhs {
			sel, ok := to.(*ast.SelectorExpr)
			if !ok {
				continue
			}
			v, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Var)
			if ok && !v.IsField() && v.Pkg() != nil && v.Pkg() != pass.Pkg {
				report(to, "%s.%s is set while others may read it: set it in func main, or through a function of %s", v.Pkg().Name(), v.Name(), v.Pkg().Name())
			}
		}
		return true
	})
	return nil, nil
}
