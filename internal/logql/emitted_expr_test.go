package logql

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// emittedSQL is the ClickHouse text e emits, with each argument written in
// place of its placeholder.
func emittedSQL(t *testing.T, e chplan.Expr) string {
	t.Helper()
	b := chsql.NewBuilder()
	if err := b.Expr(e); err != nil {
		t.Fatalf("emit: %v", err)
	}
	text, args, err := b.Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return withArguments(t, text, args)
}

// emittedStatement is the ClickHouse statement plan emits, with each
// argument written in place of its placeholder.
func emittedStatement(t *testing.T, plan chplan.Node) string {
	t.Helper()
	text, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	return withArguments(t, text, args)
}

// withArguments is text with each of args written in place of its
// placeholder.
func withArguments(t *testing.T, text string, args []any) string {
	t.Helper()
	var out strings.Builder
	for _, arg := range args {
		before, after, ok := strings.Cut(text, "?")
		if !ok {
			t.Fatalf("%d arguments for the placeholders of %s", len(args), text)
		}
		out.WriteString(before)
		if s, ok := arg.(string); ok {
			fmt.Fprintf(&out, "'%s'", s)
		} else {
			fmt.Fprint(&out, arg)
		}
		text = after
	}
	return out.String() + text
}

// logPlan lowers a limited, backward log query over the default schema.
func logPlan(t *testing.T, query string, opts LowerOpts) chplan.Node {
	t.Helper()
	expr, err := syntax.ParseExpr(query)
	if err != nil {
		t.Fatalf("parse %s: %v", query, err)
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	opts.LogLineLimit, opts.LogLineBackward = 100, true
	plan, err := LowerAtRangeOpts(context.Background(), expr, schema.DefaultOTelLogs(), start, start.Add(time.Minute), 0, opts)
	if err != nil {
		t.Fatalf("lower %s: %v", query, err)
	}
	return plan
}

// emittedFilters are the conjuncts of every filter of plan, top filter
// first, as they are emitted.
func emittedFilters(t *testing.T, plan chplan.Node) []string {
	t.Helper()
	var out []string
	for n := plan; n != nil; n = inputOf(n) {
		if f, ok := n.(*chplan.Filter); ok {
			for _, c := range conjuncts(f.Predicate) {
				out = append(out, emittedSQL(t, c))
			}
		}
	}
	return out
}

// emittedColumn is the value plan defines under alias, as it is emitted: the
// topmost definition, or "" when plan defines none.
func emittedColumn(t *testing.T, plan chplan.Node, alias string) string {
	t.Helper()
	for n := plan; n != nil; n = inputOf(n) {
		p, ok := n.(*chplan.Project)
		if !ok {
			continue
		}
		for _, proj := range p.Projections {
			if proj.Alias != alias {
				continue
			}
			if col, ok := proj.Expr.(*chplan.ColumnRef); !ok || col.Name != alias {
				return emittedSQL(t, proj.Expr)
			}
		}
	}
	return ""
}
