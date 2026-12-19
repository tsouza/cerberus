package nightly

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
)

// TestNightlyMux_MountsTheBootWiring reads nightlyMux's source: its one
// assignment to the handler's lowerer table is the whole table from
// choptwire.RangeLowerers, the table cmd/cerberus boots with
// (cmd/cerberus's TestNativeRangeLowerers_AreChoptwire and
// TestLowererSites_TakeNativeRangeLowerers pin that side). So no sentinel
// measures a plan production never dispatches (#4031): a table built any
// other way, or one lowerer set on its own beside it, fails here.
func TestNightlyMux_MountsTheBootWiring(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "realch_perfnightly_integration_test.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var assignments []*ast.AssignStmt
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "nightlyMux" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if as, ok := n.(*ast.AssignStmt); ok && assignsLowerers(as) {
				assignments = append(assignments, as)
			}
			return true
		})
	}
	if len(assignments) != 1 {
		t.Fatalf("nightlyMux assigns the handler's lowerers %d times, want once", len(assignments))
	}
	as := assignments[0]
	if got := types.ExprString(as.Lhs[0]) + " = " + types.ExprString(as.Rhs[0]); got != "handler.Lowerers = choptwire.RangeLowerers(set)" {
		t.Fatalf("nightlyMux's lowerer assignment is `%s`, not `handler.Lowerers = choptwire.RangeLowerers(set)`", got)
	}
}

// assignsLowerers reports whether as assigns the lowerer table or one of its
// fields.
func assignsLowerers(as *ast.AssignStmt) bool {
	for _, lhs := range as.Lhs {
		for e := lhs; e != nil; {
			sel, ok := e.(*ast.SelectorExpr)
			if !ok {
				break
			}
			if sel.Sel.Name == "Lowerers" {
				return true
			}
			e = sel.X
		}
	}
	return false
}
