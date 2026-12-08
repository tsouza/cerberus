package chplan

import (
	"testing"
	"time"
)

// recursiveScanTestInner is a metrics inner carrying a recursive spans scan at
// the top level (a structural closure over the nested-set numbering) and one
// inside a per-trace subquery (a spanset-aggregate operand's cohort holding
// its own structural closure).
func recursiveScanTestInner() *Filter {
	return &Filter{
		Input: &StructuralJoin{
			Left:  &NestedSetAnnotate{Input: perTraceTestScan()},
			Right: perTraceTestScan(),
			Op:    StructuralDescendant,
		},
		Predicate: &InSubquery{
			Left: &ColumnRef{Name: "TraceId"},
			Subquery: &Aggregate{
				Input:   &StructuralJoin{Left: perTraceTestScan(), Right: perTraceTestScan(), Op: StructuralChild},
				GroupBy: []Expr{&ColumnRef{Name: "TraceId"}},
			},
		},
	}
}

// recursiveScanTestWindow is a RangeWindow whose Offset, Range and Step all
// differ, so a stamp that dropped any of them, or read Step for Range, lands
// on a different bound.
func recursiveScanTestWindow() *RangeWindow {
	start := time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)
	return &RangeWindow{
		Range: 5 * time.Minute, Step: time.Minute, Offset: 2 * time.Minute,
		Start: start, End: start.Add(time.Hour), TimestampColumn: "Timestamp",
	}
}

// TestWindowMetricsRecursiveScans drives windowMetricsRecursiveScans through
// each arm of its guard. With a request window and a recursive scan, every
// top-level recursive scan reads the RangeWindow's input span
// (Start - Offset - Range, End - Offset] — inclusive bounds, so the lower one
// moves one nanosecond later — and the recursive scan inside the per-trace
// subquery reads that span widened by the lookback on both sides. Every other
// arm returns inner itself, and inner is never modified.
func TestWindowMetricsRecursiveScans(t *testing.T) {
	t.Parallel()
	const lookback = perTraceTestLookback

	t.Run("stamps", func(t *testing.T) {
		t.Parallel()
		rw := recursiveScanTestWindow()
		inner := recursiveScanTestInner()
		before := CloneNode(inner)
		out := windowMetricsRecursiveScans(rw, inner, lookback)
		if !inner.Equal(before) {
			t.Fatal("windowMetricsRecursiveScans modified inner")
		}
		got, ok := out.(*Filter)
		if !ok || got == inner {
			t.Fatalf("returned %T (same node: %v), want a stamped copy of the Filter", out, out == Node(inner))
		}

		wantStart := rw.Start.Add(-rw.Offset).Add(-rw.Range).UnixNano() + 1
		wantEnd := rw.End.Add(-rw.Offset).UnixNano()
		join, ok := got.Input.(*StructuralJoin)
		if !ok {
			t.Fatalf("top-level input is %T, want *StructuralJoin", got.Input)
		}
		if join.WindowStartNano != wantStart || join.WindowEndNano != wantEnd {
			t.Errorf("top-level StructuralJoin window = [%d, %d], want [%d, %d]",
				join.WindowStartNano, join.WindowEndNano, wantStart, wantEnd)
		}
		if join.TimestampColumn != "" {
			t.Errorf("top-level StructuralJoin TimestampColumn = %q, want it kept empty", join.TimestampColumn)
		}
		numbering, ok := join.Left.(*NestedSetAnnotate)
		if !ok {
			t.Fatalf("join left is %T, want *NestedSetAnnotate", join.Left)
		}
		if numbering.WindowStartNano != wantStart || numbering.WindowEndNano != wantEnd {
			t.Errorf("top-level NestedSetAnnotate window = [%d, %d], want [%d, %d]",
				numbering.WindowStartNano, numbering.WindowEndNano, wantStart, wantEnd)
		}

		cohorts := CohortSubqueries(got.Predicate)
		if len(cohorts) != 1 {
			t.Fatalf("%d cohort subqueries, want 1", len(cohorts))
		}
		agg, ok := cohorts[0].Subquery.(*Aggregate)
		if !ok {
			t.Fatalf("cohort subquery is %T, want *Aggregate", cohorts[0].Subquery)
		}
		cohortJoin, ok := agg.Input.(*StructuralJoin)
		if !ok {
			t.Fatalf("cohort input is %T, want *StructuralJoin", agg.Input)
		}
		wantCohortStart := wantStart - lookback.Nanoseconds()
		wantCohortEnd := wantEnd + lookback.Nanoseconds()
		if cohortJoin.WindowStartNano != wantCohortStart || cohortJoin.WindowEndNano != wantCohortEnd {
			t.Errorf("per-trace StructuralJoin window = [%d, %d], want [%d, %d]",
				cohortJoin.WindowStartNano, cohortJoin.WindowEndNano, wantCohortStart, wantCohortEnd)
		}
	})

	t.Run("zero_range_reads_step", func(t *testing.T) {
		t.Parallel()
		rw := recursiveScanTestWindow()
		rw.Range = 0
		join := &StructuralJoin{Left: perTraceTestScan(), Right: perTraceTestScan(), Op: StructuralChild}
		got, ok := windowMetricsRecursiveScans(rw, join, lookback).(*StructuralJoin)
		if !ok || got == join {
			t.Fatalf("returned %T (same node: %v), want a stamped copy", got, got == join)
		}
		wantStart := rw.Start.Add(-rw.Offset).Add(-rw.Step).UnixNano() + 1
		if got.WindowStartNano != wantStart {
			t.Errorf("WindowStartNano = %d, want %d", got.WindowStartNano, wantStart)
		}
	})

	// Each case returns inner itself, untouched.
	noWindow := recursiveScanTestWindow()
	noWindow.Start = time.Time{}
	noEnd := recursiveScanTestWindow()
	noEnd.End = time.Time{}
	identity := []struct {
		name  string
		rw    *RangeWindow
		inner Node
	}{
		{"no_request_window", noWindow, recursiveScanTestInner()},
		{"no_request_end", noEnd, recursiveScanTestInner()},
		{"nil_window", nil, recursiveScanTestInner()},
		{"nil_inner", recursiveScanTestWindow(), nil},
		{"no_recursive_scan", recursiveScanTestWindow(), &Filter{Input: perTraceTestScan(), Predicate: perTraceTestCohort()}},
	}
	for _, tc := range identity {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var before Node
			if tc.inner != nil {
				before = CloneNode(tc.inner)
			}
			got := windowMetricsRecursiveScans(tc.rw, tc.inner, lookback)
			if got != tc.inner {
				t.Fatalf("returned %T, want inner itself", got)
			}
			if tc.inner != nil && !tc.inner.Equal(before) {
				t.Fatal("windowMetricsRecursiveScans modified inner")
			}
		})
	}
}
