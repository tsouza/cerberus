package chsql

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// sharedSubplanScan returns a Scan whose own statement renders to exactly
// bodyBytes bytes, padded through the length of one projected column name.
func sharedSubplanScan(t *testing.T, bodyBytes int) (*chplan.Scan, string) {
	t.Helper()
	scan := func(pad string) *chplan.Scan {
		return &chplan.Scan{
			Table:   "otel_traces",
			Columns: []string{"TraceId", "SpanId", pad},
			Roles: []chplan.Column{
				{Name: "TraceId", Role: chplan.RoleTraceID},
				{Name: "SpanId", Role: chplan.RoleSpanID},
			},
		}
	}
	render := func(s *chplan.Scan) string {
		sql, _, _, err := newEmitter(context.Background()).renderInline(s)
		if err != nil {
			t.Fatalf("render scan: %v", err)
		}
		return sql
	}
	const minPad = "p"
	pad := strings.Repeat(minPad, len(minPad)+bodyBytes-len(render(scan(minPad))))
	s := scan(pad)
	body := render(s)
	if len(body) != bodyBytes {
		t.Fatalf("padded scan renders %d bytes; want %d", len(body), bodyBytes)
	}
	return s, body
}

// TestRenderShared_HoistsARepeatFromTheFloorUp pins the hoisting threshold
// on a node two parents share: a body one byte short of
// minSharedSubplanHoistBytes is inlined at both occurrences, and a body of
// exactly that size is declared once as a CTE that both occurrences
// reference.
func TestRenderShared_HoistsARepeatFromTheFloorUp(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		bodyBytes int
		hoisted   bool
	}{
		{"one byte below the floor", minSharedSubplanHoistBytes - 1, false},
		{"at the floor", minSharedSubplanHoistBytes, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scan, body := sharedSubplanScan(t, tc.bodyBytes)
			sql, _, err := Emit(context.Background(), &chplan.SetOperation{
				Left: scan, Right: scan, Op: chplan.SetUnion,
				TraceIDColumn: "TraceId", SpanIDColumn: "SpanId",
			})
			if err != nil {
				t.Fatalf("Emit: %v", err)
			}
			copies, refs := strings.Count(sql, body), strings.Count(sql, "SELECT * FROM "+sharedSubplanCTEPrefix)
			wantCopies, wantRefs := 2, 0
			if tc.hoisted {
				wantCopies, wantRefs = 1, 2
			}
			if copies != wantCopies || refs != wantRefs {
				t.Errorf("shared %d-byte body: %d copies and %d CTE references; want %d and %d in\n%s",
					tc.bodyBytes, copies, refs, wantCopies, wantRefs, sql)
			}
		})
	}
}

// TestScalarSubquery_BindsARepeatOnce pins the scalar front of the
// shared-subplan pass: a scalar subquery the statement renders twice is
// bound once on the outermost statement, `WITH (<body>) AS
// _shared_scalar_N`, and both reads use the name; one rendered once stays
// inline.
func TestScalarSubquery_BindsARepeatOnce(t *testing.T) {
	t.Parallel()

	scalar := func() chplan.Expr { return &chplan.ScalarSubquery{Input: &chplan.Scan{Table: "otel_metrics_gauge"}} }
	body, _, _, err := newEmitter(context.Background()).renderInline(&chplan.Scan{Table: "otel_metrics_gauge"})
	if err != nil {
		t.Fatalf("render the body: %v", err)
	}
	for _, tc := range []struct {
		name  string
		reads int
		bound bool
	}{
		{"read once", 1, false},
		{"read twice", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			projections := make([]chplan.Projection, tc.reads)
			for i := range projections {
				projections[i] = chplan.Projection{Expr: scalar(), Alias: "s" + strconv.Itoa(i)}
			}
			sql, _, err := Emit(context.Background(), &chplan.Project{Input: &chplan.Scan{Table: "otel_metrics_sum"}, Projections: projections})
			if err != nil {
				t.Fatalf("Emit: %v", err)
			}
			copies := strings.Count(sql, "("+body+")")
			if !tc.bound {
				if copies != tc.reads || strings.Contains(sql, sharedScalarPrefix) {
					t.Errorf("a scalar read once renders %d copies, binding %v; want it inline once in\n%s",
						copies, strings.Contains(sql, sharedScalarPrefix), sql)
				}
				return
			}
			if !strings.HasPrefix(sql, "WITH ("+body+") AS "+sharedScalarPrefix) || copies != 1 {
				t.Errorf("a scalar read twice is not bound once on the outermost statement (%d copies) in\n%s", copies, sql)
			}
			name := sharedScalarPrefix + "1"
			if n := strings.Count(sql, name); n != tc.reads+1 {
				t.Errorf("%s appears %d times; want its binding and %d reads in\n%s", name, n, tc.reads, sql)
			}
		})
	}
}

// TestMayRunUnderLegacyAnalyzer pins the plans whose scalar subqueries stay
// inline: one with a node anywhere beneath its root that
// chplan.NativeHistogramAnalyzerHazard reports, and no other.
func TestMayRunUnderLegacyAnalyzer(t *testing.T) {
	t.Parallel()

	scan := &chplan.Scan{Table: "otel_metrics_exponential_histogram"}
	deep := &chplan.Project{Input: &chplan.Filter{Input: &chplan.HistogramProjection{Input: scan}}}
	if !mayRunUnderLegacyAnalyzer(deep) {
		t.Error("a plan with a HistogramProjection two levels down may not run under the legacy analyzer")
	}
	if mayRunUnderLegacyAnalyzer(&chplan.Project{Input: &chplan.Filter{Input: scan}}) {
		t.Error("a plan with no hazard node may run under the legacy analyzer")
	}
}
