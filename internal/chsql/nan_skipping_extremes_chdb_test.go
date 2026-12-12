//go:build chdb

package chsql

import (
	"fmt"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsqltest"
)

// nanExtremeGroup is one group of sample values in the order the server reads
// them, with the max and min Prometheus's max_over_time / min_over_time (and
// max / min) answer over it: a NaN loses to every number, and the answer is
// NaN only when every value is NaN.
type nanExtremeGroup struct {
	name     string
	values   []string
	max, min string
}

var nanExtremeGroups = []nanExtremeGroup{
	{"NaN read first", []string{"nan", "4", "1", "5"}, "5", "1"},
	{"NaN read last", []string{"4", "1", "5", "nan"}, "5", "1"},
	{"NaN between", []string{"4", "nan", "5", "1"}, "5", "1"},
	{"every value NaN", []string{"nan", "nan"}, "nan", "nan"},
	{"infinities beside NaN", []string{"nan", "-inf", "inf"}, "inf", "-inf"},
}

// nanExtremeRows renders a group as rows read in the listed order: a
// single-block subquery with no ORDER BY reaches the aggregate in row order.
func nanExtremeRows(values []string) string {
	rows := make([]string, len(values))
	for i, v := range values {
		rows[i] = fmt.Sprintf("SELECT %d AS i, toFloat64(%s) AS v", i, v)
	}
	return "(" + strings.Join(rows, " UNION ALL ") + " ORDER BY i)"
}

// TestNaNSkippingExtremeFrag_ChDB executes the NaN-skipping max and min
// aggregates (FnMaxSkipNaN / FnMinSkipNaN, and the direct max_over_time /
// min_over_time aggregate) over groups whose NaN arrives first, last, in
// between, or alone.
func TestNaNSkippingExtremeFrag_ChDB(t *testing.T) {
	db := chsqltest.OpenIsolatedChDB(t)
	for _, g := range nanExtremeGroups {
		for _, c := range []struct {
			fn   chplan.Fn
			want string
		}{{chplan.FnMax, g.max}, {chplan.FnMin, g.min}} {
			t.Run(fmt.Sprintf("%s/%s", c.fn, g.name), func(t *testing.T) {
				frag, _ := Render(nanSkippingExtremeFrag(c.fn, Col("v")))
				var got string
				if err := db.QueryRow("SELECT toString(" + frag + ") FROM " + nanExtremeRows(g.values)).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != c.want {
					t.Fatalf("%s over %v = %s, want %s", c.fn, g.values, got, c.want)
				}
			})
		}
	}
}

// TestNaNSkippingForEachFrag_ChDB executes the position-wise NaN-skipping
// fold the native vector aggregation answers max / min with: per position a
// NaN cell loses to every present number, a position of NaN cells answers
// NaN, and a position no series has a cell at stays NULL.
func TestNaNSkippingForEachFrag_ChDB(t *testing.T) {
	db := chsqltest.OpenIsolatedChDB(t)
	const grids = `(
		SELECT 1 AS i, [toNullable(nan), toNullable(4.0), CAST(NULL, 'Nullable(Float64)'), toNullable(nan)] AS grid
		UNION ALL SELECT 2 AS i, [toNullable(5.0), toNullable(nan), CAST(NULL, 'Nullable(Float64)'), CAST(NULL, 'Nullable(Float64)')] AS grid
		UNION ALL SELECT 3 AS i, [toNullable(1.0), toNullable(2.0), CAST(NULL, 'Nullable(Float64)'), CAST(NULL, 'Nullable(Float64)')] AS grid
		ORDER BY i)`
	for _, c := range []struct {
		fn   chplan.Fn
		want string
	}{
		{chplan.FnMaxSkipNaN, "[5,4,NULL,nan]"},
		{chplan.FnMinSkipNaN, "[1,2,NULL,nan]"},
	} {
		t.Run(string(c.fn), func(t *testing.T) {
			frag, _ := Render(nanSkippingForEachFrag(nativeGridVectorAggFn[c.fn], Col("grid")))
			var got string
			if err := db.QueryRow("SELECT toString(" + frag + ") FROM " + grids).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("%s = %s, want %s", c.fn, got, c.want)
			}
		})
	}
}

// TestFusedExtremeReducers_ChDB executes the fused subquery reducers of
// max_over_time / min_over_time over per-anchor value arrays carrying a NaN.
func TestFusedExtremeReducers_ChDB(t *testing.T) {
	db := chsqltest.OpenIsolatedChDB(t)
	for _, g := range nanExtremeGroups {
		for _, c := range []struct {
			fn   string
			want string
		}{{"max_over_time", g.max}, {"min_over_time", g.min}} {
			t.Run(c.fn+"/"+g.name, func(t *testing.T) {
				reduce, ok := fusedOuterReducer(c.fn)
				if !ok {
					t.Fatalf("%s has no fused reducer", c.fn)
				}
				frag, _ := Render(reduce(BareIdent("vals")))
				var got string
				query := "SELECT toString(" + frag + ") FROM (SELECT [" + strings.Join(floatLiterals(g.values), ", ") + "] AS vals)"
				if err := db.QueryRow(query).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != c.want {
					t.Fatalf("%s over %v = %s, want %s", c.fn, g.values, got, c.want)
				}
			})
		}
	}
}

func floatLiterals(values []string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = "toFloat64(" + v + ")"
	}
	return out
}

// TestTsOfExtremeFrag_NaN_ChDB executes ts_of_max_over_time /
// ts_of_min_over_time's key over windows carrying NaN samples. Prometheus
// scans the window in time order, replaces a NaN running extreme with the
// next sample, never lets a NaN candidate replace a number, and keeps the
// LATEST of equal extremes; a window of NaNs alone reports its latest
// sample.
func TestTsOfExtremeFrag_NaN_ChDB(t *testing.T) {
	db := chsqltest.OpenIsolatedChDB(t)
	for _, c := range []struct {
		name             string
		values           []string
		tsOfMax, tsOfMin string
	}{
		{"NaN first", []string{"nan", "5", "3"}, "2", "3"},
		{"NaN between", []string{"5", "nan", "3"}, "1", "3"},
		{"NaN last", []string{"3", "5", "nan"}, "2", "1"},
		{"equal extremes around NaN", []string{"5", "nan", "5", "1", "1"}, "3", "5"},
		{"every value NaN", []string{"nan", "nan", "nan"}, "3", "3"},
	} {
		pairs := make([]string, len(c.values))
		for i, v := range c.values {
			pairs[i] = fmt.Sprintf("(toDateTime64(%d, 9), toFloat64(%s))", i+1, v)
		}
		window := "(SELECT [" + strings.Join(pairs, ", ") + "] AS window_pairs)"
		for _, want := range []struct {
			max  bool
			want string
		}{{true, c.tsOfMax}, {false, c.tsOfMin}} {
			t.Run(fmt.Sprintf("%s/max=%v", c.name, want.max), func(t *testing.T) {
				frag, _ := Render(tsOfExtremeFrag(want.max, 0))
				var got string
				if err := db.QueryRow("SELECT toString(" + frag + ") FROM " + window).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != want.want {
					t.Fatalf("ts_of extreme (max=%v) over %v = %s, want %s", want.max, c.values, got, want.want)
				}
			})
		}
	}
}
