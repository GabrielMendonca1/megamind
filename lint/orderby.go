package main

import (
	"go/ast"
	"go/constant"
	"regexp"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// orderBy: a query that keeps some rows of an order says which ones when two
// rows are equal. Without it a page repeats or loses rows of one instant.
var orderBy = &analysis.Analyzer{
	Name: "orderby",
	Doc:  "ORDER BY with a LIMIT, or in a query built with OrderBy, ends in a column no two rows share (// lint:orderby reason)",
	Run:  runOrderBy,
}

var (
	orderClause = regexp.MustCompile(`(?is)\bORDER\s+BY\s+(.*?)\s*\bLIMIT\b`)
	direction   = regexp.MustCompile(`(?i)\s+(ASC|DESC)$`)
	unique      = regexp.MustCompile(`(?i)(^|[._])(id|rowid|event_id|session_id|device|seq|slug|key|name|email|offset)$`)
)

// lastColumn is the column an order ends in.
func lastColumn(order string) string {
	depth, start := 0, 0
	for i, c := range order {
		switch c {
		case '(':
			depth++
		case ')':
			if depth--; depth < 0 { // the end of OVER (… ORDER BY …) or a subquery
				return clean(order[start:i])
			}
		case ',':
			if depth == 0 {
				start = i + 1
			}
		}
	}
	return clean(order[start:])
}

func clean(column string) string {
	return strings.Trim(direction.ReplaceAllString(strings.TrimSpace(column), ""), "[]{}` ")
}

func runOrderBy(pass *analysis.Pass) (any, error) {
	report := reporter(pass)
	inConcat := map[ast.Expr]bool{}
	inspect(pass, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BinaryExpr, *ast.BasicLit, *ast.Ident:
			e := n.(ast.Expr)
			if inConcat[e] {
				return true
			}
			sql := text(pass, e)
			if b, ok := e.(*ast.BinaryExpr); ok {
				markConcat(b, inConcat)
			}
			if _, ident := e.(*ast.Ident); ident || sql == "" {
				return true
			}
			for _, m := range orderClause.FindAllStringSubmatch(sql, -1) {
				if col := lastColumn(m[1]); !unique.MatchString(col) && !strings.Contains(m[1], hole) {
					report(n, "the order ends in %q, which two rows can share: add the id", col)
				}
			}
		case *ast.CallExpr:
			// q.OrderBy(…): what reads the rows cuts or pages them later.
			by, ok := n.Fun.(*ast.SelectorExpr)
			if !ok || len(n.Args) == 0 || by.Sel.Name != "OrderBy" && by.Sel.Name != "AndOrderBy" {
				return true
			}
			sql := text(pass, n.Args[len(n.Args)-1])
			if col := lastColumn(sql); !unique.MatchString(strings.TrimSpace(strings.ReplaceAll(col, hole, ""))) {
				report(n, "the order ends in %q, which two rows can share: add the id", strings.ReplaceAll(col, hole, "…"))
			}
		}
		return true
	})
	return nil, nil
}

const hole = "\x00"

// text is the string of e, with a hole for each part only known when it runs.
func text(pass *analysis.Pass, e ast.Expr) string {
	e = ast.Unparen(e)
	if tv := pass.TypesInfo.Types[e]; tv.Value != nil && tv.Value.Kind() == constant.String {
		return constant.StringVal(tv.Value)
	}
	if b, ok := e.(*ast.BinaryExpr); ok {
		return text(pass, b.X) + text(pass, b.Y)
	}
	return hole
}

func markConcat(b *ast.BinaryExpr, seen map[ast.Expr]bool) {
	for _, e := range []ast.Expr{b.X, b.Y} {
		e = ast.Unparen(e)
		seen[e] = true
		if inner, ok := e.(*ast.BinaryExpr); ok {
			markConcat(inner, seen)
		}
	}
}
