package nightly

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"testing"

	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
)

// wiringServers are the release lines the lowerer tables are compared on:
// the perf-nightly matrix's lines and the supported floor.
var wiringServers = []chopt.Version{{Major: 24, Minor: 8}, {Major: 25, Minor: 9}, {Major: 26, Minor: 3}, {Major: 26, Minor: 8}, {Major: 26, Minor: 9}}

// TestHarnessLowerers_AreTheBootWiring pins #4031: for every resolved set a
// boot can reach on these servers, the harness mounts the boot wiring's
// lowerer table (cmd/cerberus nativeRangeLowerers is choptwire.RangeLowerers),
// so no sentinel measures a plan production never dispatches.
func TestHarnessLowerers_AreTheBootWiring(t *testing.T) {
	for _, server := range wiringServers {
		for _, capability := range []chopt.Capability{chopt.CapabilityAvailable, chopt.CapabilityForbidden} {
			set, _, err := chopt.Resolve(chopt.Config{Optimizations: "auto", Capability: capability}, server)
			if err != nil {
				t.Fatalf("resolve auto on %v: %v", server, err)
			}
			if got, want := harnessLowerers(set), choptwire.RangeLowerers(set); !reflect.DeepEqual(got, want) {
				t.Errorf("ClickHouse %d.%d, capability %v: the harness's lowerer table\n%+v\nis not the boot wiring's\n%+v",
					server.Major, server.Minor, capability, got, want)
			}
		}
	}
}

// TestNightlyMux_MountsHarnessLowerers reads nightlyMux's source: its one
// assignment to the handler's lowerer table is the whole table from
// harnessLowerers, so a field set on its own (the classic-histogram lowerer
// alone, #4031) cannot come back beside it.
func TestNightlyMux_MountsHarnessLowerers(t *testing.T) {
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
	call, ok := assignments[0].Rhs[0].(*ast.CallExpr)
	if lhs, isSel := assignments[0].Lhs[0].(*ast.SelectorExpr); !isSel || lhs.Sel.Name != "Lowerers" || !ok || !isIdent(call.Fun, "harnessLowerers") {
		t.Fatalf("nightlyMux's lowerer assignment is not `handler.Lowerers = harnessLowerers(set)`")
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

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}
