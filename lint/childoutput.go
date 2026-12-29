package main

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

// childOutput: a process that is started and left says where its errors go.
// Without that they go nowhere: the daemon that replaced another had no log.
var childOutput = &analysis.Analyzer{
	Name: "childoutput",
	Doc:  "a command that is only started has its Stderr set in the same function (// lint:childoutput reason)",
	Run:  runChildOutput,
}

func runChildOutput(pass *analysis.Pass) (any, error) {
	report := reporter(pass)
	inspect(pass, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			return true
		}
		set := map[types.Object]bool{}
		started := map[types.Object]ast.Node{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				for _, to := range n.Lhs {
					if o := command(pass, to, "Stderr"); o != nil {
						set[o] = true
					}
				}
			case *ast.CallExpr:
				if o := command(pass, n.Fun, "StderrPipe"); o != nil {
					set[o] = true
				}
				if o := command(pass, n.Fun, "Start"); o != nil {
					started[o] = n
				}
			}
			return true
		})
		for o, at := range started {
			if !set[o] {
				report(at, "nobody sees what %s says when it fails: set its Stderr", o.Name())
			}
		}
		return false
	})
	return nil, nil
}

// command is x in x.name, when x is an *exec.Cmd.
func command(pass *analysis.Pass, e ast.Expr, name string) types.Object {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return nil
	}
	p, ok := pass.TypesInfo.TypeOf(sel.X).(*types.Pointer)
	if !ok {
		return nil
	}
	n, ok := p.Elem().(*types.Named)
	if !ok || n.Obj().Name() != "Cmd" || n.Obj().Pkg() == nil || n.Obj().Pkg().Path() != "os/exec" {
		return nil
	}
	return root(pass, sel.X)
}
