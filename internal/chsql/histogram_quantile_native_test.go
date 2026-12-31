package chsql_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// TestEmit_HistogramQuantileNative_NilInput rejects an IR node with no
// Input — the emitter would otherwise dereference nil while trying to
// recurse for the subquery.
func TestEmit_HistogramQuantileNative_NilInput(t *testing.T) {
	t.Parallel()

	plan := &chplan.HistogramQuantileNative{
		Phi:                        0.95,
		ScaleColumn:                "Scale",
		ZeroCountColumn:            "ZeroCount",
		ZeroThresholdColumn:        "ZeroThreshold",
		PositiveOffsetColumn:       "PositiveOffset",
		PositiveBucketCountsColumn: "PositiveBucketCounts",
	}
	_, _, err := chsql.Emit(context.Background(), plan)
	if err == nil {
		t.Fatalf("Emit(HistogramQuantileNative with nil Input) returned nil error")
	}
	if !errors.Is(err, chsql.ErrUnsupported) {
		t.Errorf("expected wrapped ErrUnsupported; got %v", err)
	}
}

// TestEmit_HistogramQuantileNative_NoZeroThresholdColumn pins the
// constant-zero zero-bucket configuration: an empty
// ZeroThresholdColumn means the physical schema does not persist the
// OTLP zero_threshold field (the upstream OTel-CH exp-histogram DDL
// doesn't), so the emitted SQL must reference no ZeroThreshold
// identifier and use a literal 0. for the zero-bucket width instead.
func TestEmit_HistogramQuantileNative_NoZeroThresholdColumn(t *testing.T) {
	t.Parallel()

	plan := &chplan.HistogramQuantileNative{
		Input:                      nativeQuantileTestInput(false),
		Phi:                        0.95,
		ScaleColumn:                "Scale",
		ZeroCountColumn:            "ZeroCount",
		PositiveOffsetColumn:       "PositiveOffset",
		PositiveBucketCountsColumn: "PositiveBucketCounts",
		NegativeOffsetColumn:       "NegativeOffset",
		NegativeBucketCountsColumn: "NegativeBucketCounts",
		CountColumn:                "Count",
		SumColumn:                  "Sum",
	}
	sql, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit(HistogramQuantileNative without ZeroThresholdColumn): %v", err)
	}
	if strings.Contains(sql, "ZeroThreshold") {
		t.Errorf("emitted SQL references ZeroThreshold despite the schema persisting none:\n%s", sql)
	}
	// Without a zero_threshold the band is the point 0 however the
	// distribution is shaped, so no clamp of it is rendered.
	const constantZeroBand = "multiIf(`_cerb_hq_idx` = `_cerb_hq_nlen` + 1, 0., "
	if !strings.Contains(sql, constantZeroBand) {
		t.Errorf("emitted SQL does not render the constant-0 zero-bucket interpolation:\n%s", sql)
	}
}

func TestEmit_HistogramQuantileNative_LegacyColumnsDoNotDriveInput(t *testing.T) {
	t.Parallel()

	base := &chplan.HistogramQuantileNative{
		Input:                      nativeQuantileTestInput(true),
		Phi:                        0.95,
		ScaleColumn:                "Scale",
		ZeroCountColumn:            "ZeroCount",
		ZeroThresholdColumn:        "ZeroThreshold",
		PositiveOffsetColumn:       "PositiveOffset",
		PositiveBucketCountsColumn: "PositiveBucketCounts",
		NegativeOffsetColumn:       "NegativeOffset",
		NegativeBucketCountsColumn: "NegativeBucketCounts",
		CountColumn:                "Count",
		SumColumn:                  "Sum",
	}

	cases := []struct {
		name string
		mut  func(*chplan.HistogramQuantileNative)
	}{
		{"missing PositiveBucketCounts", func(h *chplan.HistogramQuantileNative) { h.PositiveBucketCountsColumn = "" }},
		{"missing PositiveOffset", func(h *chplan.HistogramQuantileNative) { h.PositiveOffsetColumn = "" }},
		{"missing NegativeBucketCounts", func(h *chplan.HistogramQuantileNative) { h.NegativeBucketCountsColumn = "" }},
		{"missing NegativeOffset", func(h *chplan.HistogramQuantileNative) { h.NegativeOffsetColumn = "" }},
		{"missing Scale", func(h *chplan.HistogramQuantileNative) { h.ScaleColumn = "" }},
		{"missing ZeroCount", func(h *chplan.HistogramQuantileNative) { h.ZeroCountColumn = "" }},
		// ZeroThresholdColumn is intentionally NOT in this list: an
		// empty value is the valid "schema persists no zero_threshold"
		// configuration (the upstream OTel-CH DDL has no such column)
		// and renders a constant-0 zero-bucket width — see
		// TestEmit_HistogramQuantileNative_NoZeroThresholdColumn.
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := *base
			tc.mut(&h)
			_, _, err := chsql.Emit(context.Background(), &h)
			if err != nil {
				t.Errorf("Emit: %v", err)
			}
		})
	}
}

// TestEmit_HistogramQuantileNative_ShapeSanity emits SQL for a
// well-formed IR node and asserts the key tokens that prove the
// Phase 4 algorithm landed in the right shape: the reference's bound
// fractions staged once and read through Go's log2 and exp2,
// arrayConcat(arrayReverse(NegativeBucketCounts), [ZeroCount],
// PositiveBucketCounts) cum-sum over the full walk,
// length(NegativeBucketCounts) boundary, negative/zero/positive
// interpolation branches, and edge cases (total=0, phi<0 -> -inf,
// phi>1 -> +inf, phi==0 / phi==1 in-domain saturation).
func TestEmit_HistogramQuantileNative_ShapeSanity(t *testing.T) {
	t.Parallel()

	plan := &chplan.HistogramQuantileNative{
		Input:                      nativeQuantileTestInput(true),
		Phi:                        0.95,
		ScaleColumn:                "Scale",
		ZeroCountColumn:            "ZeroCount",
		ZeroThresholdColumn:        "ZeroThreshold",
		PositiveOffsetColumn:       "PositiveOffset",
		PositiveBucketCountsColumn: "PositiveBucketCounts",
		NegativeOffsetColumn:       "NegativeOffset",
		NegativeBucketCountsColumn: "NegativeBucketCounts",
		CountColumn:                "Count",
		SumColumn:                  "Sum",
		GroupBy:                    []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
		GroupByAliases:             []string{"Attributes"},
		MetricNameColumn:           "MetricName",
		AttributesColumn:           "Attributes",
		TimestampColumn:            "TimeUnix",
	}
	sql, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}

	wantTokens := []string{
		// The bucket bounds come out of one map over their indices
		// that reads the reference's precalculated fractions, and the
		// interpolation runs through Go's log2 (its frexp split) and
		// exp2 (its argument reduction).
		"arrayMap((_eb_i, _hq_scale) -> ",
		"reinterpretAsFloat64(arrayElement(CAST(",
		"reinterpretAsUInt64(",
		"arrayConcat(arrayReverse(`NegativeBucketCounts`), [`ZeroCount`], `PositiveBucketCounts`)",
		// phi = 0.95 >= 0.5, so the rank walk runs BACKWARD from the top
		// bucket (#2066) — rank = (1 - phi) * Count, tested against the
		// count at or above each bucket, which is the bucket array
		// accumulated from the TOP rather than the forward cum-sum's
		// complement.
		"arrayReverse(arrayCumSum(arrayReverse(arrayConcat(arrayReverse(`NegativeBucketCounts`), [`ZeroCount`], `PositiveBucketCounts`))))",
		"arrayLastIndex(c -> c >= (0.050000000000000044 * ",
		"length(`NegativeBucketCounts`)",
		// A literal phi settles the phi = 0 / phi = 1 saturation at emit
		// time, so phi = 0.95 never reads the lowest / highest POPULATED
		// bucket; the computed-phi case of
		// TestEmit_HistogramQuantileNative_WalkDirection pins the runtime
		// branches, and TestMutation_HQNativePopulatedEdges_RenderedOnlyWhereRead
		// the plans that read them.
		"if(if(`_cerb_hq_field_Count` = 0, 1, if(`_cerb_hq_field_Count` < 0, isNaN(`_cerb_hq_field_Sum`), 0)), nan, " +
			"if(`_cerb_hq_idx` = 0, ",
		// The zero band is one-sidedly clamped (#1836): a distribution
		// with no negative buckets cannot have observed anything below
		// 0, so its band starts at 0 rather than -ZeroThreshold, and
		// the mirror holds for a distribution with no positive
		// buckets. Both arms must appear, and the interpolation must
		// span lower -> upper rather than the unclamped 2*ZeroThreshold
		// width.
		"if(if(`_cerb_hq_nlen` = 0, `_cerb_hq_plen` > 0, 0), 0., -`_cerb_hq_field_ZeroThreshold`)",
		"if(if(`_cerb_hq_plen` = 0, `_cerb_hq_nlen` > 0, 0), 0., `_cerb_hq_field_ZeroThreshold`)",
		"FROM `otel_metrics_exponential_histogram`",
	}
	// The unclamped fixed-width band is precisely the bug #1836 fixes;
	// its reappearance means the clamp was lost.
	if strings.Contains(sql, "2 * `_cerb_hq_field_ZeroThreshold`") {
		t.Errorf("SQL renders the unclamped 2*ZeroThreshold zero band (#1836)\n--- sql ---\n%s", sql)
	}
	// The level settles its own comparisons, and an equality inside an OR
	// makes ClickHouse hash every query beneath its column.
	for _, tok := range []string{"0.95 < ", "0.95 > ", "0.95 != ", "1 - 0.95", "`_cerb_hq_field_Count` = 0 OR"} {
		if strings.Contains(sql, tok) {
			t.Errorf("SQL carries %q, which a literal level never needs\n--- sql ---\n%s", tok, sql)
		}
	}
	for _, tok := range wantTokens {
		if !strings.Contains(sql, tok) {
			t.Errorf("SQL missing expected token %q\n--- sql ---\n%s", tok, sql)
		}
	}

	// Native-path SQL must NOT mention classic-histogram columns
	// (BucketCounts, ExplicitBounds). PositiveBucketCounts /
	// NegativeBucketCounts substring-match BucketCounts; use the
	// quoted form ``BucketCounts`` to differentiate the bare
	// classic-table column name from its native-prefixed siblings.
	for _, banned := range []string{"`BucketCounts`", "`ExplicitBounds`"} {
		if strings.Contains(sql, banned) {
			t.Errorf("SQL contains classic-histogram token %q (should be native-only)\n--- sql ---\n%s", banned, sql)
		}
	}

	// Parenthesis balance — a quick guard against the easy class of bugs
	// in this emitter (nested if()s with edge cases). Counts the run.
	opens := strings.Count(sql, "(")
	closes := strings.Count(sql, ")")
	if opens != closes {
		t.Errorf("parenthesis imbalance: %d open, %d close", opens, closes)
	}
}

// TestEmit_HistogramQuantileNative_StagesTheStopIndexOnce pins the stage
// that keeps the native rank walk from being rendered at every use: the stop
// index is computed once, in a derived query of its own, and the running
// count, the fraction and the value index read it as a column. Rendered at
// every use instead, each reader carries the rank-walk lambda again, and on
// ClickHouse's analyzer that repetition is planning cost. The bucket walk and
// its running counts are short expressions written out where they are read.
func TestEmit_HistogramQuantileNative_StagesTheStopIndexOnce(t *testing.T) {
	t.Parallel()

	sql, _, err := chsql.Emit(context.Background(), hqNativePlan(0.25, nil))
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}

	const stage = "arrayFirstIndex(c -> c >= (0.25 * `Count`), " +
		"arrayCumSum(arrayConcat(arrayReverse(`NegativeBucketCounts`), [`ZeroCount`], `PositiveBucketCounts`))) AS `_cerb_hq_idx`"
	if got := strings.Count(sql, stage); got != 1 {
		t.Errorf("SQL stages the stop index %d times, want 1: %q\n--- sql ---\n%s", got, stage, sql)
	}
	if got := strings.Count(sql, "arrayFirstIndex(c -> c >= ("); got != 1 {
		t.Errorf("SQL renders the rank walk %d times, want 1\n--- sql ---\n%s", got, sql)
	}
	const runningCount = "toFloat64(least(arrayCumSum(arrayConcat(arrayReverse(`NegativeBucketCounts`), [`ZeroCount`], `PositiveBucketCounts`))[`_cerb_hq_idx`], `Count`))"
	if !strings.Contains(sql, runningCount) {
		t.Errorf("the running count does not read the staged stop index: want %q\n--- sql ---\n%s", runningCount, sql)
	}
}

// TestEmit_HistogramQuantileNative_BindsWithoutLambdaCopies pins how the
// native quantile binds its per-row values: as staged derived-query columns,
// never as lambda parameters over one-element arrays, and no lambda body
// reads a bucket array or the input boundary's tuple that carries them.
// ClickHouse copies a value into the one-element array it is mapped over,
// and copies every column a lambda body captures once per element, so
// stacking such bindings over the bucket arrays multiplied the per-row array
// copies and raised the query's peak memory by about half on the nightly
// native-histogram sentinel. The exponential interpolation's Go log2 / exp2
// mirrors and the bounds' map do bind through lambdas, but over staged
// per-row scalars and the constant bound-fraction table only.
func TestEmit_HistogramQuantileNative_BindsWithoutLambdaCopies(t *testing.T) {
	t.Parallel()

	plans := map[string]chplan.Node{
		"single forward":  hqNativePlan(0.25, nil),
		"single backward": hqNativePlan(0.95, nil),
		"plural": nativeQuantilesPlan(
			chplan.HistogramQuantileLevel{Phi: 0.25, Label: "0.25"},
			chplan.HistogramQuantileLevel{Phi: 0.95, Label: "0.95"},
		),
	}
	for name, plan := range plans {
		sql := emitQuantilesSQL(t, plan)
		if !strings.Contains(sql, " AS `_cerb_hq_idx`") {
			t.Errorf("%s: native quantile SQL does not stage the stop index\n--- sql ---\n%s", name, sql)
		}
		if strings.Contains(sql, ")[1]") {
			t.Errorf("%s: native quantile SQL contains %q, a lambda binding over a one-element array\n--- sql ---\n%s", name, ")[1]", sql)
		}
		maps := arrayMapLambdaBodies(sql)
		if len(maps) == 0 {
			t.Errorf("%s: native quantile SQL has no exponential-interpolation map\n--- sql ---\n%s", name, sql)
		}
		for _, call := range maps {
			for _, array := range []string{"`NegativeBucketCounts`", "`PositiveBucketCounts`", "`_cerb_histogram_input`", "`_cerb_hq_row`"} {
				if strings.Contains(call, array) {
					t.Errorf("%s: a lambda in the native quantile SQL reads the array %s, which ClickHouse copies per mapped element:\n%s", name, array, call)
				}
			}
		}
	}
}

// arrayMapLambdaBodies answers the lambda body of every arrayMap call in
// sql: the text from the call's opening parenthesis up to the comma that
// ends its lambda argument, leaving out the arrays it maps over.
func arrayMapLambdaBodies(sql string) []string {
	const call = "arrayMap("
	var bodies []string
	for at := 0; ; {
		start := strings.Index(sql[at:], call)
		if start < 0 {
			return bodies
		}
		start += at + len(call)
		depth, end := 0, start
		for ; end < len(sql); end++ {
			switch sql[end] {
			case '(', '[':
				depth++
			case ')', ']':
				depth--
			case ',':
				if depth == 0 {
					bodies = append(bodies, sql[start:end])
					end = len(sql)
				}
			}
		}
		at = start
	}
}

// TestEmit_HistogramQuantileNative_StagesOverBoundary pins the nesting of the
// native quantile over its input: the ARRAY JOIN materialization boundary,
// then the stop index's derived query, the ARRAY JOIN that reduces the row to
// its keys and scalars, the query that unpacks them beside the bounds, and the
// quantile's own SELECT. With output keys that are plain input columns, every
// stage reads the histogram fields straight off the boundary's tuple; a key
// the tuple cannot supply keeps the unpacking derived query between the
// boundary and the first stage.
func TestEmit_HistogramQuantileNative_StagesOverBoundary(t *testing.T) {
	t.Parallel()

	withAttributes := func(rename map[string]string) *chplan.Scan {
		input := nativeQuantileTestInput(true)
		input.Columns = append([]string{"Attributes"}, input.Columns...)
		input.Roles = append([]chplan.Column{{Name: "Attributes", Role: chplan.RoleAttributes}}, input.Roles...)
		for i, name := range input.Columns {
			if to, ok := rename[name]; ok {
				input.Columns[i], input.Roles[i].Name = to, to
			}
		}
		return input
	}
	attributes := &chplan.ColumnRef{Name: "Attributes"}

	const boundary = "SELECT arrayJoin([(`Attributes`, `Count`, "
	// heads are the SELECTs from the quantile's own, which publishes the key
	// as alias, down to rest: the unpacked row, the reduction of the row to
	// its key and scalars, and the stop index.
	heads := func(alias, key string, rest ...string) []string {
		return append([]string{
			"SELECT `_cerb_hq_key_0` AS `" + alias + "`, if(if(`_cerb_hq_field_Count` = 0, 1, ",
			"SELECT `_cerb_hq_row`.1 AS `_cerb_hq_key_0`, `_cerb_hq_row`.2 AS `_cerb_hq_field_Count`, ",
			"SELECT arrayJoin([(" + key + ", ",
			"SELECT *, arrayFirstIndex(c -> c >= (0.25 * ",
		}, rest...)
	}
	cases := []struct {
		name    string
		input   *chplan.Scan
		groupBy chplan.Expr
		aliases []string
		// wantHeads are the leading text of the outermost SELECTs, from the
		// quantile's own down to the materialization boundary.
		wantHeads []string
	}{
		{
			name:      "input column key reads the boundary tuple",
			input:     withAttributes(nil),
			groupBy:   attributes,
			aliases:   []string{"Attributes"},
			wantHeads: heads("Attributes", "`_cerb_histogram_input`.1", boundary),
		},
		{
			name:      "aliased input column key keeps its alias",
			input:     withAttributes(nil),
			groupBy:   attributes,
			aliases:   []string{"labels"},
			wantHeads: heads("labels", "`_cerb_histogram_input`.1", boundary),
		},
		{
			name:    "computed key keeps the unpacking query",
			input:   withAttributes(nil),
			groupBy: &chplan.FuncCall{Fn: chplan.FnMapSort, Args: []chplan.Expr{attributes}},
			aliases: []string{"Attributes"},
			wantHeads: heads("Attributes", "mapSort(`Attributes`)",
				"SELECT `_cerb_histogram_input`.1 AS `Attributes`, `_cerb_histogram_input`.2 AS `Count`, ",
				boundary),
		},
		{
			name:    "non-identifier field reads the boundary tuple",
			input:   withAttributes(map[string]string{"Sum": "sum.total"}),
			groupBy: attributes,
			aliases: []string{"Attributes"},
			wantHeads: heads("Attributes", "`_cerb_histogram_input`.1",
				"SELECT arrayJoin([(`Attributes`, `Count`, `sum.total`, "),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan := hqNativePlan(0.25, nil)
			plan.Input = tc.input
			plan.GroupBy = []chplan.Expr{tc.groupBy}
			plan.GroupByAliases = tc.aliases
			sql, _, err := chsql.Emit(context.Background(), plan)
			if err != nil {
				t.Fatalf("Emit: %v", err)
			}
			rest := sql
			for i, head := range tc.wantHeads {
				at := strings.Index(rest, "SELECT ")
				if at < 0 || !strings.HasPrefix(rest[at:], head) {
					t.Fatalf("SELECT #%d does not start with %q\n--- sql ---\n%s", i+1, head, sql)
				}
				rest = rest[at+len("SELECT "):]
			}
		})
	}
}

// hqNativePlan builds a well-formed native-quantile IR node over the
// default OTel-CH exp-histogram column names, so the walk-direction
// tests differ only in the phi they carry.
func hqNativePlan(phi float64, phiExpr chplan.Expr) *chplan.HistogramQuantileNative {
	return &chplan.HistogramQuantileNative{
		Input:                      nativeQuantileTestInput(true),
		Phi:                        phi,
		PhiExpr:                    phiExpr,
		ScaleColumn:                "Scale",
		ZeroCountColumn:            "ZeroCount",
		ZeroThresholdColumn:        "ZeroThreshold",
		PositiveOffsetColumn:       "PositiveOffset",
		PositiveBucketCountsColumn: "PositiveBucketCounts",
		NegativeOffsetColumn:       "NegativeOffset",
		NegativeBucketCountsColumn: "NegativeBucketCounts",
		CountColumn:                "Count",
		SumColumn:                  "Sum",
		GroupBy:                    []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
		GroupByAliases:             []string{"Attributes"},
		MetricNameColumn:           "MetricName",
		AttributesColumn:           "Attributes",
		TimestampColumn:            "TimeUnix",
	}
}

// TestEmit_HistogramQuantileNative_WalkDirection pins the two-direction
// rank walk (#2066). Reference Prometheus walks a native histogram's
// buckets forward for phi < 0.5 and BACKWARD from the top bucket for
// phi >= 0.5 (promql/quantile.go: `if math.IsNaN(h.Sum) || q < 0.5`).
// The two agree everywhere except at an exact rank tie, where the
// forward walk stops on the bucket whose cumulative count ends at the
// target and the backward walk stops on the next POPULATED bucket — so
// a histogram with equal mass either side of an empty zero bucket
// answered phi = 0.5 with the wrong SIGN while only the forward arm
// existed.
//
// A literal phi resolves the direction at emit time and must render
// exactly ONE arm; a computed phi cannot, and must render a runtime
// dispatch carrying both.
func TestEmit_HistogramQuantileNative_WalkDirection(t *testing.T) {
	t.Parallel()

	// The forward arm scans the bottom-up cum-sum for the first bucket
	// reaching phi * Count; the backward arm scans the TOP-DOWN running
	// count (revCum) for the last bucket still reaching (1 - phi) * Count.
	// The backward running count is accumulated rather than derived as
	// `total - cum`, because the subtraction loses low-order bits once a
	// window fold has scaled the buckets and that moves an exact rank tie.
	const (
		fwdWalk = "arrayFirstIndex(c -> "
		revWalk = "arrayLastIndex(c -> "
		revCum  = "arrayReverse(arrayCumSum(arrayReverse(arrayConcat(arrayReverse(`NegativeBucketCounts`), [`ZeroCount`], `PositiveBucketCounts`))))"
		fwdRank = "c >= ("
		revRank = "c >= ("
	)
	cases := []struct {
		name    string
		phi     float64
		phiExpr chplan.Expr
		want    []string
		notWant []string
	}{
		{
			name:    "below-half-walks-forward",
			phi:     0.25,
			want:    []string{fwdWalk + fwdRank + "0.25 * "},
			notWant: []string{"0.75 * ", revWalk + revRank, revCum},
		},
		{
			// The exact boundary: reference flips AT 0.5, not above it —
			// but only when Sum is finite. Reference forces the forward
			// arm regardless of phi when Sum is NaN (cerberus issue
			// #2072), so BOTH arms now ride behind a runtime
			// `isNaN(Sum)` dispatch for phi >= reverseWalkPhi, mirroring
			// the computed-phi case below.
			name: "at-half-walks-backward",
			phi:  0.5,
			want: []string{
				revWalk + revRank + "0.5 * ",
				revCum,
				"isNaN(`Sum`)",
				fwdWalk + fwdRank + "0.5 * ",
			},
		},
		{
			name: "above-half-walks-backward",
			phi:  0.95,
			want: []string{
				revWalk + revRank + "0.050000000000000044 * ",
				revCum,
				"isNaN(`Sum`)",
				fwdWalk + fwdRank + "0.95 * ",
			},
		},
		{
			// A computed phi is unknown until the row is evaluated, so
			// both arms ride behind a runtime `phi < 0.5` dispatch.
			name:    "computed-phi-dispatches-at-runtime",
			phiExpr: &chplan.ColumnRef{Name: "PhiCol"},
			want: []string{
				"`_cerb_hq_phi` < 0.5",
				"`_cerb_hq_phi` = 0",
				"`_cerb_hq_phi` = 1",
				"1 - `_cerb_hq_phi`",
				"isNaN(`_cerb_hq_phi`)",
				revCum,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sql, _, err := chsql.Emit(context.Background(), hqNativePlan(tc.phi, tc.phiExpr))
			if err != nil {
				t.Fatalf("Emit: %v", err)
			}
			for _, tok := range tc.want {
				if !strings.Contains(sql, tok) {
					t.Errorf("SQL missing expected token %q\n--- sql ---\n%s", tok, sql)
				}
			}
			for _, tok := range tc.notWant {
				if strings.Contains(sql, tok) {
					t.Errorf("SQL carries the wrong walk arm, token %q\n--- sql ---\n%s", tok, sql)
				}
			}
		})
	}
}
