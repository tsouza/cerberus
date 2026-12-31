package chsql_test

import (
	"context"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// answerTracesMarker is the AnswerTraces every plan of the test carries, as
// the emitter renders it.
const answerTracesMarker = "`TraceId` = 'answer'"

// TestEmitStructural_AnswerTracesConfineEveryWalk pins where a relation's
// AnswerTraces render: once at the start of each of its walks — the rooted
// walk every recursive relation gates its left operand by, the inverse
// closure a union adds, and the climb of a direct relation — and in no step,
// which would test it again at each level. A phase-B restriction replaces it.
func TestEmitStructural_AnswerTracesConfineEveryWalk(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		op         chplan.StructuralOp
		restricted []string
		want       int
	}{
		{"descendant", chplan.StructuralDescendant, nil, 1},
		{"negated ancestor", chplan.StructuralNotAncestor, nil, 1},
		// A union writes the gated left operand in both of its arms.
		{"union descendant", chplan.StructuralUnionDescendant, nil, 3},
		{"child", chplan.StructuralChild, nil, 1},
		{"phase B", chplan.StructuralDescendant, []string{"aabb"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan := structuralClosurePlan()
			plan.Op = tc.op
			plan.TraceIDRestriction = tc.restricted
			plan.AnswerTraces = &chplan.Binary{
				Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "TraceId"}, Right: &chplan.InlineString{V: "answer"},
			}
			sql, _, err := chsql.Emit(context.Background(), plan)
			if err != nil {
				t.Fatalf("Emit: %v", err)
			}
			if got := strings.Count(sql, answerTracesMarker); got != tc.want {
				t.Errorf("the answer traces render %d times, want %d:\n%s", got, tc.want, sql)
			}
			for _, step := range strings.Split(sql, "UNION ALL SELECT DISTINCT t.")[1:] {
				end := strings.Index(step, ") SELECT DISTINCT")
				if end >= 0 && strings.Contains(step[:end], answerTracesMarker) {
					t.Errorf("a step tests the answer traces:\n%s", step[:end])
				}
			}
		})
	}
}

// TestEmitNestedSetAnnotate_AnswerTraces pins the same for a nested-set
// numbering: its AnswerTraces render at the start of its walk alone, and not
// at all in a walk of the newest traces a TraceLimit keeps.
func TestEmitNestedSetAnnotate_AnswerTraces(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		traceLimit int64
		want       int
	}{{0, 1}, {20, 0}} {
		plan := nsAnnotateOver(nsFilterScan("SpanKind", "Server"))
		plan.TraceLimit = tc.traceLimit
		plan.AnswerTraces = &chplan.Binary{
			Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "TraceId"}, Right: &chplan.InlineString{V: "answer"},
		}
		sql, _, err := chsql.Emit(context.Background(), plan)
		if err != nil {
			t.Fatalf("Emit: %v", err)
		}
		if got := strings.Count(sql, answerTracesMarker); got != tc.want {
			t.Errorf("trace limit %d: the answer traces render %d times, want %d:\n%s", tc.traceLimit, got, tc.want, sql)
		}
	}
}
