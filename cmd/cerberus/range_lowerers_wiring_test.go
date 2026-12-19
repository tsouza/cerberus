package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
)

// TestNativeRangeLowerers_AreChoptwire pins the boot wiring's range-lowerer
// table to choptwire.RangeLowerers for every resolved set a boot reaches on
// the perf-nightly lines and the supported floor. The perf-nightly harness
// mounts choptwire.RangeLowerers (test/perf/nightly's
// TestNightlyMux_MountsTheBootWiring, #4031), so a boot table built any
// other way would leave the nightly sentinels measuring a plan production
// never dispatches.
func TestNativeRangeLowerers_AreChoptwire(t *testing.T) {
	servers := []chopt.Version{{Major: 24, Minor: 8}, {Major: 25, Minor: 9}, {Major: 26, Minor: 3}, {Major: 26, Minor: 8}, {Major: 26, Minor: 9}}
	for _, server := range servers {
		for _, capability := range []chopt.Capability{chopt.CapabilityAvailable, chopt.CapabilityForbidden} {
			set, _, err := chopt.Resolve(chopt.Config{Optimizations: "auto", Capability: capability}, server)
			if err != nil {
				t.Fatalf("resolve auto on %v: %v", server, err)
			}
			if got, want := nativeRangeLowerers(set), choptwire.RangeLowerers(set); !reflect.DeepEqual(got, want) {
				t.Errorf("ClickHouse %d.%d, capability %v: the boot wiring's lowerer table\n%+v\nis not choptwire.RangeLowerers'\n%+v",
					server.Major, server.Minor, capability, got, want)
			}
		}
	}
}

// lowererSitesWanted is how many places in this package hand the PromQL
// handler its range-lowerer table: the boot (main.go) and the live
// capability reprobe (chopt_reprobe.go).
const lowererSitesWanted = 2

// TestLowererSites_TakeNativeRangeLowerers reads this package's source: every
// place that hands the PromQL handler a range-lowerer table, by assigning
// its Lowerers field (or a field of it), keying Lowerers in a composite
// literal, or calling SetLowerers, hands it nativeRangeLowerers(...) whole.
// With TestNativeRangeLowerers_AreChoptwire, that makes the table every
// served request lowers with the one the perf-nightly harness measures
// (#4031): a site that builds its own table, or sets one lowerer beside
// it, fails here.
func TestLowererSites_TakeNativeRangeLowerers(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	sites := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, site := range lowererSites(file) {
			sites++
			if !isCallTo(site.value, "nativeRangeLowerers") {
				t.Errorf("%s: %s takes %s, not nativeRangeLowerers(...)", fset.Position(site.pos), site.what, types.ExprString(site.value))
			}
		}
	}
	if sites != lowererSitesWanted {
		t.Errorf("found %d places that hand the handler its lowerer table, want %d (the boot and the reprobe); a new one must take nativeRangeLowerers(...) and be counted here",
			sites, lowererSitesWanted)
	}
}

// lowererSite is one place a range-lowerer table is handed over: what form
// it takes, and the value handed.
type lowererSite struct {
	pos   token.Pos
	what  string
	value ast.Expr
}

// lowererSites finds every assignment to a Lowerers field or one of its
// fields, every Lowerers key of a composite literal, and every SetLowerers
// call in file.
func lowererSites(file *ast.File) []lowererSite {
	var sites []lowererSite
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				if reachesLowerers(lhs) && i < len(n.Rhs) {
					sites = append(sites, lowererSite{pos: n.Pos(), what: "an assignment to " + types.ExprString(lhs), value: n.Rhs[i]})
				}
			}
		case *ast.KeyValueExpr:
			if id, ok := n.Key.(*ast.Ident); ok && id.Name == "Lowerers" {
				sites = append(sites, lowererSite{pos: n.Pos(), what: "a Lowerers field of a composite literal", value: n.Value})
			}
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "SetLowerers" && len(n.Args) == 1 {
				sites = append(sites, lowererSite{pos: n.Pos(), what: "a SetLowerers call", value: n.Args[0]})
			}
		}
		return true
	})
	return sites
}

// reachesLowerers reports whether e is a Lowerers field or a field of one
// (h.Lowerers, h.Lowerers.Classic).
func reachesLowerers(e ast.Expr) bool {
	for {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		if sel.Sel.Name == "Lowerers" {
			return true
		}
		e = sel.X
	}
}

// isCallTo reports whether e calls the package-level function name.
func isCallTo(e ast.Expr, name string) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	id, ok := call.Fun.(*ast.Ident)
	return ok && id.Name == name
}
