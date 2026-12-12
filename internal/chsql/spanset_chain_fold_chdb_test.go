//go:build chdb

package chsql_test

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/chsqltest"
	"github.com/tsouza/cerberus/internal/schema"
	tql "github.com/tsouza/cerberus/internal/traceql"
	"github.com/tsouza/cerberus/internal/traceql/ast"
)

// foldSeed is traces of every shape a structural relation reads
// differently: a rooted tree five levels deep, a trace whose spans hang off
// a parent that is not stored (unrooted) beside a rooted one, a root whose
// parent is the all-zero SpanId and a chain below it, two roots of one
// trace with children each, a span stored twice, a span outside the trace
// window, and spans inside the trace window but outside the statement
// window, which a union relation answering with its rows drops. Each span carries `k`, x or y, which the operands filter on.
const foldSeed = "INSERT INTO otel_traces VALUES " +
	"('t1','r1','','r1','Server',1,toDateTime64('2026-06-27 14:45:00',9),'Unset','','','',map('k','x'),map())," +
	"('t1','a','r1','a','Server',1,toDateTime64('2026-06-27 14:45:01',9),'Unset','','','',map('k','y'),map())," +
	"('t1','b','r1','b','Server',1,toDateTime64('2026-06-27 14:45:02',9),'Unset','','','',map('k','x'),map())," +
	"('t1','c','a','c','Server',1,toDateTime64('2026-06-27 14:45:03',9),'Unset','','','',map('k','x'),map())," +
	"('t1','d','a','d','Server',1,toDateTime64('2026-06-27 14:45:04',9),'Unset','','','',map('k','y'),map())," +
	"('t1','e','c','e','Server',1,toDateTime64('2026-06-27 14:45:05',9),'Unset','','','',map('k','x'),map())," +
	"('t1','f','e','f','Server',1,toDateTime64('2026-06-27 14:45:06',9),'Unset','','','',map('k','y'),map())," +
	"('t2','o1','gone','o1','Server',1,toDateTime64('2026-06-27 14:45:00',9),'Unset','','','',map('k','x'),map())," +
	"('t2','o2','o1','o2','Server',1,toDateTime64('2026-06-27 14:45:01',9),'Unset','','','',map('k','y'),map())," +
	"('t2','o3','o1','o3','Server',1,toDateTime64('2026-06-27 14:45:02',9),'Unset','','','',map('k','x'),map())," +
	"('t2','q0','','q0','Server',1,toDateTime64('2026-06-27 14:45:03',9),'Unset','','','',map('k','y'),map())," +
	"('t2','q1','q0','q1','Server',1,toDateTime64('2026-06-27 14:45:04',9),'Unset','','','',map('k','x'),map())," +
	"('t3','s0','0000000000000000','s0','Server',1,toDateTime64('2026-06-27 14:45:00',9),'Unset','','','',map('k','x'),map())," +
	"('t3','s1','s0','s1','Server',1,toDateTime64('2026-06-27 14:45:01',9),'Unset','','','',map('k','x'),map())," +
	"('t3','s2','s1','s2','Server',1,toDateTime64('2026-06-27 14:45:02',9),'Unset','','','',map('k','x'),map())," +
	"('t3','s3','s2','s3','Server',1,toDateTime64('2026-06-27 14:45:03',9),'Unset','','','',map('k','y'),map())," +
	"('t3','s4','s3','s4','Server',1,toDateTime64('2026-06-27 14:45:04',9),'Unset','','','',map('k','x'),map())," +
	"('t4','p','','p','Server',1,toDateTime64('2026-06-27 14:45:00',9),'Unset','','','',map('k','x'),map())," +
	"('t4','q','','q','Server',1,toDateTime64('2026-06-27 14:45:01',9),'Unset','','','',map('k','y'),map())," +
	"('t4','p1','p','p1','Server',1,toDateTime64('2026-06-27 14:45:02',9),'Unset','','','',map('k','x'),map())," +
	"('t4','p2','p','p2','Server',1,toDateTime64('2026-06-27 14:45:03',9),'Unset','','','',map('k','y'),map())," +
	"('t4','q1','q','q1','Server',1,toDateTime64('2026-06-27 14:45:04',9),'Unset','','','',map('k','y'),map())," +
	"('t5','z','','z','Server',1,toDateTime64('2026-06-27 14:45:00',9),'Unset','','','',map('k','x'),map())," +
	"('t5','z1','z','z1','Server',1,toDateTime64('2026-06-27 14:45:01',9),'Unset','','','',map('k','y'),map())," +
	"('t5','z1','z','z1','Server',1,toDateTime64('2026-06-27 14:45:01',9),'Unset','','','',map('k','y'),map())," +
	"('t5','z2','z1','z2','Server',1,toDateTime64('2026-06-20 10:00:00',9),'Unset','','','',map('k','x'),map())," +
	"('t5','z3','z2','z3','Server',1,toDateTime64('2026-06-27 14:45:02',9),'Unset','','','',map('k','x'),map())," +
	"('t6','w0','','w0','Server',1,toDateTime64('2026-06-27 14:00:00',9),'Unset','','','',map('k','x'),map())," +
	"('t6','w1','w0','w1','Server',1,toDateTime64('2026-06-27 14:45:00',9),'Unset','','','',map('k','y'),map())," +
	"('t6','w2','w1','w2','Server',1,toDateTime64('2026-06-27 14:00:01',9),'Unset','','','',map('k','x'),map())," +
	"('t6','w3','w0','w3','Server',1,toDateTime64('2026-06-27 14:45:01',9),'Unset','','','',map('k','x'),map())," +
	"('t6','w4','w2','w4','Server',1,toDateTime64('2026-06-27 14:45:02',9),'Unset','','','',map('k','y'),map())," +
	"('t6','w5','w2','w5','Server',1,toDateTime64('2026-06-27 14:00:02',9),'Unset','','','',map('k','y'),map())"

// foldOperands are the operands the chains combine.
var foldOperands = []string{`{ }`, `{ span.k = "x" }`, `{ span.k = "y" }`}

// foldOperators are every spanset operator.
var foldOperators = []string{
	">", "<", "~", ">>", "<<", "!>", "!<", "!~", "!>>", "!<<",
	"&>", "&<", "&~", "&>>", "&<<", "&&", "||",
}

// foldChains returns left-deep chains of every operator over every pattern
// of operands, as tall as height, and chains mixing operators.
func foldChains(height int) []string {
	var out []string
	chain := func(ops, operands []string) string {
		q := operands[0]
		for i, op := range ops {
			q = "(" + q + " " + op + " " + operands[i+1] + ")"
		}
		return q
	}
	for _, op := range foldOperators {
		for h := 1; h <= height; h++ {
			ops := slices.Repeat([]string{op}, h)
			for _, pattern := range [][]int{{0}, {1, 2}, {1, 1, 2}} {
				operands := make([]string, h+1)
				for i := range operands {
					operands[i] = foldOperands[pattern[i%len(pattern)]]
				}
				out = append(out, chain(ops, operands))
			}
		}
	}
	for i := range foldOperators {
		ops := []string{foldOperators[i], foldOperators[(i+5)%len(foldOperators)], foldOperators[(i+11)%len(foldOperators)]}
		out = append(out, chain(ops, []string{foldOperands[1], foldOperands[0], foldOperands[2], foldOperands[1]}))
	}
	// A union relation beneath a set operation answers with its rows, so it
	// keeps only its spans in the statement window.
	return append(
		out,
		`({ span.k = "x" } &>> { span.k = "y" }) || { span.k = "x" }`,
		`({ span.k = "x" } &> { span.k = "y" }) || { span.k = "y" }`,
		`({ span.k = "x" } &~ { }) && { span.k = "y" }`,
		`({ span.k = "x" } &< { span.k = "y" }) && { span.k = "x" }`,
		`(({ span.k = "x" } &> { }) || { span.k = "y" }) &~ { }`,
		`(({ } &>> { span.k = "y" }) && { span.k = "x" }) !< { }`,
	)
}

// spanRows runs sql and returns, for each span it answers, how many rows
// it answers the span with.
func spanRows(t *testing.T, db *sql.DB, query string, args []any) map[string]int {
	t.Helper()
	rows, err := db.Query("SELECT TraceId, SpanId, count() FROM ("+query+") GROUP BY TraceId, SpanId", args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var trace, span string
		var n uint64
		if err := rows.Scan(&trace, &span, &n); err != nil {
			t.Fatal(err)
		}
		out[trace+"/"+span] = int(n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// chainHead returns the first spanset operation of plan.
func chainHead(plan chplan.Node) chplan.Node {
	var head chplan.Node
	chplan.WalkDeep(plan, func(n chplan.Node) bool {
		switch n.(type) {
		case *chplan.StructuralJoin, *chplan.SetOperation:
			if head == nil {
				head = n
			}
		}
		return head == nil
	})
	return head
}

// TestSpansetChainFoldMatchesRelational_ChDB pins that the fold answers
// every chain with the spans, and the rows per span, its relational
// rendering answers, over either of its inputs: every operator, alone and
// mixed, over operands that match every span, some spans or none of a
// trace, on the search window, over rooted, unrooted, all-zero-rooted,
// two-rooted and duplicated spans and a span outside the trace window. The
// relational rendering is the one the spec corpus checks against reference
// Tempo; the fold renders a chain only where the relational rendering is
// past the statement bound, over the shared marks past a few distinct
// operands, and over them without the operands' disjunction past the bound
// again. Each fold over shared marks, which a chain of more than
// maxCapturedFoldOperands distinct operands renders, also reads its runs'
// operands' flags as such a chain reads them.
func TestSpansetChainFoldMatchesRelational_ChDB(t *testing.T) {
	db := chsqltest.OpenIsolatedChDB(t)
	if _, err := db.Exec(anchorWindowSpansDDL); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(foldSeed); err != nil {
		t.Fatal(err)
	}
	start, end := scanWindowEmitBounds()
	s := schema.DefaultOTelTraces()
	emitCtx := chsql.WithSpansTable(context.Background(), s.SpansTable)
	const height = 3
	answered := 0
	for _, q := range foldChains(height) {
		t.Run(q, func(t *testing.T) {
			expr, err := ast.Parse(q)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			ctx := tql.WithSearchTraceLimit(context.Background(), scanWindowEmitLimit)
			ctx = tql.WithSearchWindow(ctx, start, end)
			plan, err := tql.Lower(ctx, expr, s)
			if err != nil {
				t.Fatalf("lower: %v", err)
			}
			head := chainHead(plan)
			relational, rargs, err := chsql.Emit(emitCtx, head)
			if err != nil {
				t.Fatalf("emit: %v", err)
			}
			want := spanRows(t, db, relational, rargs)
			folds := map[string]func(context.Context, chplan.Node) (string, []any, error){
				"fold over written filters": chsql.FoldSpansetChainWritten, "fold over shared marks": chsql.FoldSpansetChainShared,
				"fold over shared marks, unpruned": chsql.FoldSpansetChainSharedUnpruned,
			}
			for _, name := range []string{"fold over shared marks", "fold over shared marks, unpruned"} {
				folds[name+", reading the runs' flags"] = chsql.OverRunFlags(folds[name])
			}
			for name, fold := range folds {
				folded, fargs, err := fold(emitCtx, head)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if got := spanRows(t, db, folded, fargs); !maps.Equal(got, want) {
					t.Errorf("%s answered %v; the relational rendering answers %v", name, sorted(got), sorted(want))
				}
			}
			if len(want) > 0 {
				answered++
			}
		})
	}
	// The chains must answer spans for the comparison to bite.
	if answered == 0 {
		t.Fatal("no chain answered a span")
	}
}

func sorted(m map[string]int) string {
	keys := slices.Sorted(maps.Keys(m))
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s×%d ", k, m[k])
	}
	return b.String()
}

// TestSpansetChainFoldSettles_ChDB pins the fold's reading of a run past
// spansetFoldSettleSteps: a run whose spans settle into a fixed set or a
// cycle of two answers, through Emit, what the relational rendering of a
// chain of the same operator answers once it has settled, a short chain of
// the same parity.
func TestSpansetChainFoldSettles_ChDB(t *testing.T) {
	db := chsqltest.OpenIsolatedChDB(t)
	for _, stmt := range []string{anchorWindowSpansDDL, foldSeed} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	start, end := scanWindowEmitBounds()
	s := schema.DefaultOTelTraces()
	emitCtx := chsql.WithSpansTable(context.Background(), s.SpansTable)
	emit := func(t *testing.T, q string) (string, []any) {
		t.Helper()
		expr, err := ast.Parse(q)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		ctx := tql.WithSearchTraceLimit(context.Background(), scanWindowEmitLimit)
		ctx = tql.WithSearchWindow(ctx, start, end)
		plan, err := tql.Lower(ctx, expr, s)
		if err != nil {
			t.Fatalf("lower: %v", err)
		}
		sql, args, err := chsql.Emit(emitCtx, chainHead(plan))
		if err != nil {
			t.Fatalf("emit: %.300v", err)
		}
		return sql, args
	}
	// The tall chains run past the settle steps by an even and an odd count;
	// each settles within the short chain's height.
	const settled = 300
	for _, op := range []string{"~", "!~", "&~", "!>", ">>"} {
		for _, extra := range []int{0, 1} {
			chain := func(n int) string { return `{ span.k = "x" }` + strings.Repeat(" "+op+" { }", n) }
			t.Run(op+"/"+strconv.Itoa(settled+extra), func(t *testing.T) {
				tall, targs := emit(t, chain(settled+extra))
				if !strings.Contains(tall, "`_sf_kept`") {
					t.Fatal("the tall chain did not render through the fold")
				}
				short, sargs := emit(t, chain(chsql.MaxRelationalSpansetChain-2+extra))
				if want, got := spanRows(t, db, short, sargs), spanRows(t, db, tall, targs); !maps.Equal(got, want) {
					t.Errorf("fold answered %v; the short chain answers %v", sorted(got), sorted(want))
				}
			})
		}
	}
}
