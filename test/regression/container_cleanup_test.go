package regression

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Every container a test starts through testcontainers-go is removed by
// test/containertest: the start call is followed at once by
// containertest.Cleanup, and nothing calls a method named Terminate directly
// — in any file, whatever it imports, since a container can reach a file that
// imports no testcontainers package through a helper in another file.
//
// A direct `t.Cleanup(func() { _ = container.Terminate(ctx) })` removes the
// container on the test's own context, which the test's deferred cancel has
// already cancelled when t.Cleanup runs; Terminate fails, the discarded error
// hides it, and in a test that disables the reaper
// (TESTCONTAINERS_RYUK_DISABLED) nothing else removes the container, so every
// run leaves a ClickHouse server running on the host. containertest.Cleanup
// removes it on a fresh bounded context and reports a failed removal.

const (
	testcontainersModule   = "github.com/testcontainers/testcontainers-go"
	containertestImport    = "github.com/tsouza/cerberus/test/containertest"
	containertestDir       = "test/containertest"
	containerCleanupFunc   = "Cleanup"
	containerTerminateFunc = "Terminate"
)

// containerStartFuncs are the testcontainers-go calls that start a
// container: the root package's Run and GenericContainer, and every module's
// Run.
var containerStartFuncs = map[string]bool{"Run": true, "GenericContainer": true}

// containerBypassFuncs are the root package's own removal helpers. Both remove
// on an unbounded context.Background, so a removal that hangs fails only when
// the whole test binary times out, not as a failure of the test that owns the
// container.
var containerBypassFuncs = map[string]bool{"CleanupContainer": true, "TerminateContainer": true}

// containerImports holds the names a file imports testcontainers-go and
// containertest under.
type containerImports struct {
	tc     map[string]bool // the root package and every module
	root   string          // the root package, "" when not imported
	helper string          // containertest, "" when not imported
}

func importsOf(file *ast.File) containerImports {
	ci := containerImports{tc: map[string]bool{}}
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		name := path[strings.LastIndex(path, "/")+1:]
		if path == testcontainersModule {
			name = "testcontainers"
		}
		if imp.Name != nil {
			name = imp.Name.Name
		}
		switch {
		case path == containertestImport:
			ci.helper = name
		case path == testcontainersModule:
			ci.root = name
			ci.tc[name] = true
		case strings.HasPrefix(path, testcontainersModule+"/modules/"):
			ci.tc[name] = true
		}
	}
	return ci
}

// scanContainerCleanup reports every place in file that starts a container
// without registering containertest.Cleanup on the next statement, or removes
// a container other than through containertest, and counts the container
// starts it saw.
func scanContainerCleanup(fset *token.FileSet, file *ast.File) (violations []string, starts int) {
	ci := importsOf(file)
	tcNames, rootName, helperName := ci.tc, ci.root, ci.helper

	var out []string
	report := func(n ast.Node, format string, args ...any) {
		out = append(out, fmt.Sprintf("%s: %s", fset.Position(n.Pos()), fmt.Sprintf(format, args...)))
	}

	// Start sites that are followed by the cleanup, found per block so the
	// next statement is known.
	covered := map[*ast.CallExpr]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		block, ok := n.(*ast.BlockStmt)
		if !ok {
			return true
		}
		for i, stmt := range block.List {
			call, lhs := startAssignment(stmt, tcNames)
			if call == nil {
				continue
			}
			starts++
			if i+1 >= len(block.List) {
				continue
			}
			if isHelperCleanupOf(block.List[i+1], helperName, lhs) {
				covered[call] = true
			}
		}
		return true
	})

	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, _ := sel.X.(*ast.Ident)
		switch {
		case pkg != nil && tcNames[pkg.Name] && containerStartFuncs[sel.Sel.Name]:
			if !covered[call] {
				report(call, "%s.%s starts a container whose next statement is not %s.%s(t, <container>)",
					pkg.Name, sel.Sel.Name, "containertest", containerCleanupFunc)
			}
		case pkg != nil && pkg.Name == rootName && containerBypassFuncs[sel.Sel.Name]:
			report(call, "%s.%s removes a container on an unbounded context; use containertest", pkg.Name, sel.Sel.Name)
		case sel.Sel.Name == containerTerminateFunc && (pkg == nil || pkg.Name != helperName):
			report(call, "direct %s call on a container; use containertest.%s or containertest.%s",
				containerTerminateFunc, containerCleanupFunc, containerTerminateFunc)
		}
		return true
	})
	return out, starts
}

// startAssignment returns the container start call stmt assigns and the name
// of the variable it assigns the container to, or nil.
func startAssignment(stmt ast.Stmt, tcNames map[string]bool) (*ast.CallExpr, string) {
	assign, ok := stmt.(*ast.AssignStmt)
	if !ok || len(assign.Rhs) != 1 || len(assign.Lhs) == 0 {
		return nil, ""
	}
	call, ok := assign.Rhs[0].(*ast.CallExpr)
	if !ok {
		return nil, ""
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil, ""
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || !tcNames[pkg.Name] || !containerStartFuncs[sel.Sel.Name] {
		return nil, ""
	}
	lhs, ok := assign.Lhs[0].(*ast.Ident)
	if !ok {
		return nil, ""
	}
	return call, lhs.Name
}

// isHelperCleanupOf reports whether stmt is `<helper>.Cleanup(<t>, <container>, ...)`.
func isHelperCleanupOf(stmt ast.Stmt, helperName, container string) bool {
	expr, ok := stmt.(*ast.ExprStmt)
	if !ok || helperName == "" {
		return false
	}
	call, ok := expr.X.(*ast.CallExpr)
	if !ok || len(call.Args) < 2 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != containerCleanupFunc {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || pkg.Name != helperName {
		return false
	}
	arg, ok := call.Args[1].(*ast.Ident)
	return ok && arg.Name == container
}

// TestEveryContainerIsRemovedThroughContainertest holds every Go file in the
// tree, whatever its build tags, to the containertest shape.
func TestEveryContainerIsRemovedThroughContainertest(t *testing.T) {
	t.Parallel()

	root := repoRootFromRegression
	fset := token.NewFileSet()
	starts := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch {
			case rel == containertestDir, d.Name() == "testdata", d.Name() == "node_modules",
				rel != "." && strings.HasPrefix(d.Name(), "."):
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		violations, n := scanContainerCleanup(fset, file)
		starts += n
		for _, v := range violations {
			t.Error(v)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	if starts == 0 {
		t.Fatal("no testcontainers-go container start found in the tree — the scan is looking for a shape that no longer exists")
	}
}

// TestContainerCleanupScanCatchesTheLeak feeds the scan the shape that leaked
// containers and the shape that replaced it, so the tree scan above cannot
// pass by recognising nothing.
func TestContainerCleanupScanCatchesTheLeak(t *testing.T) {
	t.Parallel()

	const header = `package p

import (
	"context"
	"testing"
	"time"

	tcclickhouse "github.com/testcontainers/testcontainers-go/modules/clickhouse"
	"github.com/testcontainers/testcontainers-go"

	"github.com/tsouza/cerberus/test/containertest"
)
`
	cases := []struct {
		name string
		body string
		file string // a whole file, in place of header+body
		want []string
	}{
		{
			name: "removal in a file that imports no testcontainers package",
			file: `package p

import (
	"context"
	"testing"
)

func TestX(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newRig(t)
	t.Cleanup(func() { _ = r.ctr.Terminate(ctx) })
}`,
			want: []string{"direct Terminate call"},
		},
		{
			name: "reaper disabled, removal on the test's cancelled context",
			body: `func TestX(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	t.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true")
	container, err := tcclickhouse.Run(ctx, "img")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = container.Terminate(ctx) })
}`,
			want: []string{"tcclickhouse.Run starts a container", "direct Terminate call"},
		},
		{
			name: "removal on a live context, error discarded",
			body: `func TestX(t *testing.T) {
	c, err := testcontainers.Run(context.Background(), "img")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })
}`,
			want: []string{"testcontainers.Run starts a container", "direct Terminate call"},
		},
		{
			name: "testcontainers' own unbounded helper",
			body: `func TestX(t *testing.T) {
	c, err := testcontainers.GenericContainer(context.Background(), testcontainers.GenericContainerRequest{})
	testcontainers.CleanupContainer(t, c)
	_ = err
}`,
			want: []string{"testcontainers.GenericContainer starts a container", "testcontainers.CleanupContainer removes"},
		},
		{
			name: "no removal at all",
			body: `func TestX(t *testing.T) {
	container, err := tcclickhouse.Run(context.Background(), "img")
	_, _ = container, err
}`,
			want: []string{"tcclickhouse.Run starts a container"},
		},
		{
			name: "cleanup registered for another container",
			body: `func TestX(t *testing.T) {
	a, _ := tcclickhouse.Run(context.Background(), "img")
	b, _ := tcclickhouse.Run(context.Background(), "img")
	containertest.Cleanup(t, a)
	containertest.Cleanup(t, b)
}`,
			want: []string{"tcclickhouse.Run starts a container", "tcclickhouse.Run starts a container"},
		},
		{
			name: "containertest shape",
			body: `func TestX(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	container, err := tcclickhouse.Run(ctx, "img")
	containertest.Cleanup(t, container)
	if err != nil {
		t.Fatal(err)
	}
	containertest.Terminate(t, container)
}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fset := token.NewFileSet()
			src := header + tc.body
			if tc.file != "" {
				src = tc.file
			}
			file, err := parser.ParseFile(fset, "fixture.go", src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse fixture: %v", err)
			}
			got, _ := scanContainerCleanup(fset, file)
			if len(got) != len(tc.want) {
				t.Fatalf("scan reported %d violations, want %d:\n%s", len(got), len(tc.want), strings.Join(got, "\n"))
			}
			for i, w := range tc.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("violation %d = %q, want it to mention %q", i, got[i], w)
				}
			}
		})
	}
}
