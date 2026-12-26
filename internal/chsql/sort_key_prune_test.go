package chsql

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// fallbackMatcher is a label matcher over column falling back to the resource
// map, the shape both heads lower a `service_name` matcher to.
func fallbackMatcher(op chplan.BinaryOp, column, value string) *chplan.Binary {
	return &chplan.Binary{
		Op: op,
		Left: &chplan.FuncCall{Fn: chplan.FnCoalesce, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnNullIf, Args: []chplan.Expr{&chplan.ColumnRef{Name: column}, &chplan.LitString{V: ""}}},
			&chplan.MapAccess{Map: &chplan.ColumnRef{Name: "ResourceAttributes"}, Key: &chplan.LitString{V: "service.name"}},
		}},
		Right: &chplan.LitString{V: value},
	}
}

// TestSortKeyPrune pins the values the membership condition admits per matcher,
// nil where the matcher gets none.
func TestSortKeyPrune(t *testing.T) {
	t.Parallel()
	shape := TableShape{SortColumns: []string{"Timestamp", "ServiceName"}}
	bare := &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "ServiceName"}, Right: &chplan.LitString{V: "api"}}
	otherUnset := fallbackMatcher(chplan.OpEq, "ServiceName", "api")
	otherUnset.Left.(*chplan.FuncCall).Args[0].(*chplan.FuncCall).Args[1] = &chplan.LitString{V: "0"}
	dynamic := fallbackMatcher(chplan.OpEq, "ServiceName", "")
	dynamic.Right = &chplan.ColumnRef{Name: "Body"}
	// withFirst is an equality matcher whose coalesce reads first ahead of
	// the resource map.
	withFirst := func(first chplan.Expr) *chplan.Binary {
		m := fallbackMatcher(chplan.OpEq, "ServiceName", "api")
		m.Left.(*chplan.FuncCall).Args[0] = first
		return m
	}
	column, empty := &chplan.ColumnRef{Name: "ServiceName"}, &chplan.LitString{V: ""}
	cases := []struct {
		name string
		expr chplan.Expr
		want []string
	}{
		{"equality admits the value and the empty column", fallbackMatcher(chplan.OpEq, "ServiceName", "api"), []string{"api", ""}},
		{"the empty value is admitted once", fallbackMatcher(chplan.OpEq, "ServiceName", ""), []string{""}},
		{"a finite regex admits its language", fallbackMatcher(chplan.OpMatch, "ServiceName", "api|web"), []string{"api", "web", ""}},
		{"a finite regex matching the empty string admits it once", fallbackMatcher(chplan.OpMatch, "ServiceName", "|api"), []string{"", "api"}},
		{"an unbounded regex", fallbackMatcher(chplan.OpMatch, "ServiceName", "api.*"), nil},
		{"a negated equality", fallbackMatcher(chplan.OpNe, "ServiceName", "api"), nil},
		{"a negated regex", fallbackMatcher(chplan.OpNotMatch, "ServiceName", "api|web"), nil},
		{"a column outside the sorting key", fallbackMatcher(chplan.OpEq, "SeverityText", "INFO"), nil},
		{"a matcher on the bare column", bare, nil},
		{"a fallback on another unset value", otherUnset, nil},
		{"a value read per row", dynamic, nil},
		{"a fallback from the column without nullIf", withFirst(column), nil},
		{"a fallback from another function of the column", withFirst(&chplan.FuncCall{Fn: chplan.FnIfNull, Args: []chplan.Expr{column, empty}}), nil},
		{"a qualified column", withFirst(&chplan.FuncCall{Fn: chplan.FnNullIf, Args: []chplan.Expr{&chplan.ColumnRef{Qualifier: "L", Name: "ServiceName"}, empty}}), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prune, ok := sortKeyPrune(tc.expr, shape)
			if ok != (tc.want != nil) {
				t.Fatalf("sortKeyPrune ok = %v; want %v", ok, tc.want != nil)
			}
			if !ok {
				return
			}
			in := prune.(*chplan.InList)
			if col, isCol := in.Left.(*chplan.ColumnRef); !isCol || col.Name != "ServiceName" || in.Negated {
				t.Fatalf("the condition is %#v; want a membership test on ServiceName", in)
			}
			var got []string
			for _, v := range in.List {
				got = append(got, v.(*chplan.LitString).V)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("admits %q; want %q", got, tc.want)
			}
		})
	}
}

// TestWithSortKeyPrunes pins where the condition goes, and that conjuncts
// without a prune come back as they are.
func TestWithSortKeyPrunes(t *testing.T) {
	t.Parallel()
	shape := TableShape{SortColumns: []string{"ServiceName"}}
	first := &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "Body"}, Right: &chplan.LitString{V: "x"}}
	matcher := fallbackMatcher(chplan.OpEq, "ServiceName", "api")
	last := &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "TraceId"}, Right: &chplan.LitString{V: "y"}}

	got := withSortKeyPrunes([]chplan.Expr{first, matcher, last}, shape)
	if len(got) != 4 || got[0] != chplan.Expr(first) || got[2] != chplan.Expr(matcher) || got[3] != chplan.Expr(last) {
		t.Fatalf("withSortKeyPrunes = %#v; want the condition before its matcher and every conjunct kept", got)
	}
	if _, ok := got[1].(*chplan.InList); !ok {
		t.Fatalf("conjunct before the matcher is %#v; want the membership condition", got[1])
	}
	in := []chplan.Expr{first, last}
	if out := withSortKeyPrunes(in, shape); !slices.Equal(out, in) {
		t.Fatalf("withSortKeyPrunes changed conjuncts with no matcher: %#v", out)
	}
}

// TestSortKeyPruneKeepsPrewhere pins the condition's clause: it joins a
// PREWHERE the filter has without it, and stays in WHERE otherwise.
func TestSortKeyPruneKeepsPrewhere(t *testing.T) {
	t.Parallel()
	const prune = "(`ServiceName` IN (?, ?))"
	matcher := fallbackMatcher(chplan.OpEq, "ServiceName", "api")
	metric := &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "MetricName"}, Right: &chplan.LitString{V: "up"}}
	for name, tc := range map[string]struct {
		table     string
		predicate chplan.Expr
		want      string
	}{
		"a filter with a PREWHERE": {
			table:     "otel_metrics_gauge",
			predicate: &chplan.Binary{Op: chplan.OpAnd, Left: metric, Right: matcher},
			want:      " PREWHERE (`MetricName` = ?) AND " + prune + " WHERE (coalesce(",
		},
		"a filter without one": {
			table:     "otel_logs",
			predicate: matcher,
			want:      "FROM `otel_logs` WHERE " + prune + " AND (coalesce(",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sql, _, err := Emit(context.Background(), &chplan.Filter{Input: &chplan.Scan{Table: tc.table}, Predicate: tc.predicate})
			if err != nil {
				t.Fatalf("emit: %v", err)
			}
			if !strings.Contains(sql, tc.want) {
				t.Errorf("the statement is %s; want it to hold %q", sql, tc.want)
			}
		})
	}
}
