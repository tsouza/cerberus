package chsql_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

func TestEmitHistogramQuantiles_UsesOnePluralClickHouseState(t *testing.T) {
	t.Parallel()

	plan := &chplan.HistogramQuantiles{
		Histogram: &chplan.HistogramQuantile{
			Input:                      classicQuantileTestInput(),
			BucketCountsColumn:         "BucketCounts",
			ExplicitBoundsColumn:       "ExplicitBounds",
			GroupBy:                    []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
			GroupByAliases:             []string{"Attributes"},
			AttributesColumn:           "Attributes",
			UseNativeQuantileAggregate: true,
		},
		LabelName: "quantile",
		Levels: []chplan.HistogramQuantileLevel{
			{Phi: 0.5, Label: "0.5"},
			{Phi: 0.95, Label: "0.95"},
			{Phi: 0.99, Label: "0.99"},
		},
	}

	sql, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	for token, want := range map[string]int{
		"quantilesPrometheusHistogram(": 1,
		"arrayReduce(":                  1,
		"arrayZip(":                     1,
	} {
		if got := strings.Count(sql, token); got != want {
			t.Errorf("%s occurs %d time(s), want %d\nSQL: %s", token, got, want, sql)
		}
	}
	if strings.Contains(sql, "quantilePrometheusHistogram(") {
		t.Errorf("plural plan emitted a singular ClickHouse state\nSQL: %s", sql)
	}
}

// classicQuantilesPlan is a plural classic plan over classicQuantileTestInput
// that projects three group keys: the Attributes carrier, a renamed key, and
// a key past the end of the alias list.
func classicQuantilesPlan(levels ...chplan.HistogramQuantileLevel) *chplan.HistogramQuantiles {
	return &chplan.HistogramQuantiles{
		Histogram: &chplan.HistogramQuantile{
			Input:                      classicQuantileTestInput(),
			GroupBy:                    quantilesGroupBy(),
			GroupByAliases:             quantilesGroupByAliases(),
			AttributesColumn:           "Attributes",
			UseNativeQuantileAggregate: true,
		},
		LabelName: "quantile",
		Levels:    levels,
	}
}

// nativeQuantilesPlan is the exponential-histogram sibling of
// classicQuantilesPlan. Its input carries the group keys as columns, as the
// lowering's folded-histogram input does.
func nativeQuantilesPlan(levels ...chplan.HistogramQuantileLevel) *chplan.HistogramQuantilesNative {
	input := nativeQuantileTestInput(true)
	input.Columns = append([]string{"Attributes", "MetricName", "TimeUnix"}, input.Columns...)
	input.Roles = append([]chplan.Column{
		{Name: "Attributes", Role: chplan.RoleAttributes},
		{Name: "MetricName", Role: chplan.RoleMetricName},
		{Name: "TimeUnix", Role: chplan.RoleTimestamp},
	}, input.Roles...)
	return &chplan.HistogramQuantilesNative{
		Histogram: &chplan.HistogramQuantileNative{
			Input:            input,
			GroupBy:          quantilesGroupBy(),
			GroupByAliases:   quantilesGroupByAliases(),
			AttributesColumn: "Attributes",
		},
		LabelName: "quantile",
		Levels:    levels,
	}
}

func quantilesGroupBy() []chplan.Expr {
	return []chplan.Expr{
		&chplan.ColumnRef{Name: "Attributes"},
		&chplan.ColumnRef{Name: "MetricName"},
		&chplan.ColumnRef{Name: "TimeUnix"},
	}
}

func quantilesGroupByAliases() []string { return []string{"Attributes", "Metric"} }

func emitQuantilesSQL(t *testing.T, plan chplan.Node) string {
	t.Helper()
	sql, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	return sql
}

// TestEmitHistogramQuantiles_OneRowPerLevelWithLabelledAttributes pins the
// output rows both plural emitters share: every group key under its alias,
// the key past the end of the alias list under its own name, the level label
// stamped into the Attributes carrier only, and the level's quantile as
// Value — one row per level. The classic emitter expands (label, value)
// pairs with arrayJoin in a derived query over the computed levels; the
// native one expands (label, phi) pairs with arrayJoin over its input first
// and computes one quantile at the row's phi.
func TestEmitHistogramQuantiles_OneRowPerLevelWithLabelledAttributes(t *testing.T) {
	t.Parallel()

	levels := []chplan.HistogramQuantileLevel{{Phi: 0.25, Label: "0.25"}, {Phi: 0.75, Label: "0.75"}}
	const staged = "SELECT mapConcat(mapFilter((k, v) -> k != 'quantile', `Attributes`), map('quantile', `_cerb_hq_level`.1)) AS `Attributes`, " +
		"`MetricName` AS `Metric`, `TimeUnix`, `_cerb_hq_level`.2 AS `Value` " +
		"FROM (SELECT *, arrayJoin(arrayZip(['0.25', '0.75'], `_cerb_hq_levels`)) AS `_cerb_hq_level` FROM ("
	// The native keys are computed in the reduced row and published from it.
	const native = "SELECT `_cerb_hq_key_0` AS `Attributes`, `_cerb_hq_key_1` AS `Metric`, `_cerb_hq_key_2` AS `TimeUnix`, if(isNaN(`_cerb_hq_phi`), nan, "
	const inlineRow = "SELECT arrayJoin([(mapConcat(mapFilter((k, v) -> k != 'quantile', `_cerb_histogram_input`.1), map('quantile', `_cerb_hq_level`.1)), " +
		"`_cerb_histogram_input`.2, `_cerb_histogram_input`.3, "
	computedKey := nativeQuantilesPlan(levels...)
	computedKey.Histogram.GroupBy = append([]chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnMapSort, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}}},
	}, computedKey.Histogram.GroupBy[1:]...)
	const computedRow = "SELECT arrayJoin([(mapConcat(mapFilter((k, v) -> k != 'quantile', mapSort(`Attributes`)), map('quantile', `_cerb_hq_level`.1)), " +
		"`MetricName`, `TimeUnix`, "
	// The native levels expand over the quantile's input, ahead of its stages.
	const nativeLevels = "SELECT *, arrayJoin(arrayZip(['0.25', '0.75'], [0.25, 0.75])) AS `_cerb_hq_level` FROM ("
	for name, tc := range map[string]struct {
		plan       chplan.Node
		wantPrefix string
		want       []string
	}{
		"classic":             {plan: classicQuantilesPlan(levels...), wantPrefix: staged},
		"native":              {plan: nativeQuantilesPlan(levels...), wantPrefix: native, want: []string{inlineRow, nativeLevels}},
		"native/computed key": {plan: computedKey, wantPrefix: native, want: []string{computedRow, nativeLevels}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sql := emitQuantilesSQL(t, tc.plan)
			if !strings.HasPrefix(sql, tc.wantPrefix) {
				t.Errorf("level rows:\n got: %s\nwant prefix: %s", sql, tc.wantPrefix)
			}
			for _, want := range tc.want {
				if !strings.Contains(sql, want) {
					t.Errorf("SQL does not contain %q\n--- sql ---\n%s", want, sql)
				}
			}
		})
	}
}

// TestEmitHistogramQuantilesNative_OneQuantileForEveryLevel pins the shape
// of the plural native quantile: the levels expand into rows over the
// input's ARRAY JOIN materialization boundary, and one quantile at the row's
// phi answers every level, so the quantile's stages and their analysis are
// paid once whatever the level count. It is the single-phi quantile's
// nesting plus the level expansion: the boundary, the expansion, the stop
// index, the row reduced to its scalars, the reduced row unpacked beside the
// bounds, and the quantile's own SELECT. Each walk direction's rank search
// renders once, in the stop index's stage.
func TestEmitHistogramQuantilesNative_OneQuantileForEveryLevel(t *testing.T) {
	t.Parallel()

	for _, levels := range [][]chplan.HistogramQuantileLevel{
		{{Phi: 0.25, Label: "0.25"}, {Phi: 0.9, Label: "0.9"}},
		{{Phi: 0.25, Label: "0.25"}, {Phi: 0.75, Label: "0.75"}, {Phi: 0.9, Label: "0.9"}, {Phi: 0.99, Label: "0.99"}},
	} {
		plan := nativeQuantilesPlan(levels...)
		// The lowering hands the quantile an input whose Attributes key is
		// already canonical. A raw one would get the emit path's series-key
		// repair Project spliced beneath the quantile, a level the input
		// emitted on its own does not have.
		plan.Histogram.Input = &chplan.Project{
			Input: plan.Histogram.Input,
			Replacements: []chplan.Projection{{
				Expr:  chplan.CanonicalAttributesExpr(&chplan.ColumnRef{Name: "Attributes"}),
				Alias: "Attributes",
			}},
		}
		sql := emitQuantilesSQL(t, plan)
		input, _, err := chsql.Emit(context.Background(), plan.Histogram.Input)
		if err != nil {
			t.Fatalf("Emit input: %v", err)
		}
		const boundaryExpansionStagesAndQuantile = 6
		if got, want := strings.Count(sql, "SELECT "), strings.Count(input, "SELECT ")+boundaryExpansionStagesAndQuantile; got != want {
			t.Errorf("%d levels: plural native quantile renders %d SELECTs over an input of %d, want %d\n--- sql ---\n%s",
				len(levels), got, strings.Count(input, "SELECT "), want, sql)
		}
		for _, walk := range []string{"arrayFirstIndex(c -> (if(c >= (", "arrayLastIndex(c -> (if(c >= (("} {
			if got := strings.Count(sql, walk); got != 1 {
				t.Errorf("%d levels: rank walk %q rendered %d times, want 1\n--- sql ---\n%s", len(levels), walk, got, sql)
			}
		}
	}
}

// TestEmitHistogramQuantiles_SharedAggregateCarriesEveryLevel pins the plural
// ClickHouse aggregate's parameter list and how each level reads it back. The
// parameters list every level in order, comma-separated, with an
// out-of-domain phi clamped into [0, 1] (NaN to 0) so the aggregate stays
// valid; the level's value then ignores that clamped slot and answers
// NaN / -Inf / +Inf the way Prometheus does, while an in-domain level —
// including the closed bounds 0 and 1 — reads its own 1-based slot of the
// aggregate's result array. The out-of-domain answers come before the
// empty-ladder guard, as BucketQuantile tests phi first: they hold over a
// histogram with no observations too.
func TestEmitHistogramQuantiles_SharedAggregateCarriesEveryLevel(t *testing.T) {
	t.Parallel()

	plan := classicQuantilesPlan(
		chplan.HistogramQuantileLevel{Phi: 0.5, Label: "0.5"},
		chplan.HistogramQuantileLevel{Phi: math.NaN(), Label: "NaN"},
		chplan.HistogramQuantileLevel{Phi: -0.5, Label: "-0.5"},
		chplan.HistogramQuantileLevel{Phi: 1.5, Label: "1.5"},
		chplan.HistogramQuantileLevel{Phi: 0.9, Label: "0.9"},
		chplan.HistogramQuantileLevel{Phi: 0, Label: "0"},
		chplan.HistogramQuantileLevel{Phi: 1, Label: "1"},
	)
	sql := emitQuantilesSQL(t, plan)

	const wantAggregate = "arrayReduce(concat('quantilesPrometheusHistogram(', toString(0.5), ',', toString(0), ',', " +
		"toString(0), ',', toString(1), ',', toString(0.9), ',', toString(0), ',', toString(1), ')'), "
	if !strings.Contains(sql, wantAggregate) {
		t.Errorf("aggregate parameters: want %s\nSQL: %s", wantAggregate, sql)
	}

	// An in-domain level value carries the kernel's empty-ladder guard
	// (hqClassicWriters.emptyLadderNaN).
	level := func(value string) string {
		return value + " * if(`_cerb_hqc_cum`[length(`_cerb_hqc_cum`)] = 0, nan, 1)"
	}
	wantValues := "[" + strings.Join([]string{
		level("`_cerb_hq_levels_raw`[1]"),
		"nan",
		"-inf",
		"inf",
		level("`_cerb_hq_levels_raw`[5]"),
		level("`_cerb_hq_levels_raw`[6]"),
		level("`_cerb_hq_levels_raw`[7]"),
	}, ", ") + "]"
	if !strings.Contains(sql, wantValues) {
		t.Errorf("level values: want %s\nSQL: %s", wantValues, sql)
	}
}

// TestEmitHistogramQuantiles_RejectsIncompletePlans pins that each plural
// emitter rejects a plan with no histogram, with no input under the
// histogram, or with no levels, as an unsupported plan.
func TestEmitHistogramQuantiles_RejectsIncompletePlans(t *testing.T) {
	t.Parallel()

	level := chplan.HistogramQuantileLevel{Phi: 0.5, Label: "0.5"}
	classicNoInput := classicQuantilesPlan(level)
	classicNoInput.Histogram.Input = nil
	nativeNoInput := nativeQuantilesPlan(level)
	nativeNoInput.Histogram.Input = nil
	for name, plan := range map[string]chplan.Node{
		"classic/no histogram": &chplan.HistogramQuantiles{LabelName: "quantile", Levels: []chplan.HistogramQuantileLevel{level}},
		"classic/no input":     classicNoInput,
		"classic/no levels":    classicQuantilesPlan(),
		"native/no histogram":  &chplan.HistogramQuantilesNative{LabelName: "quantile", Levels: []chplan.HistogramQuantileLevel{level}},
		"native/no input":      nativeNoInput,
		"native/no levels":     nativeQuantilesPlan(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sql, _, err := chsql.Emit(context.Background(), plan)
			if !errors.Is(err, chsql.ErrUnsupported) {
				t.Fatalf("Emit error = %v, want ErrUnsupported\nSQL: %s", err, sql)
			}
		})
	}
}

// TestEmitNativeQuantile_UnreadValueReaders pins which reads of a native
// quantile's value keep the walk over its buckets under a count, and that a
// count which only counts the rows leaves it out.
func TestEmitNativeQuantile_UnreadValueReaders(t *testing.T) {
	t.Parallel()

	const walk = "arrayCumSum("
	value := &chplan.ColumnRef{Name: "Value"}
	quantile := func() chplan.Node {
		return nativeQuantilesPlan(chplan.HistogramQuantileLevel{Phi: 0.5, Label: "0.5"})
	}
	project := func(other chplan.Expr) chplan.Node {
		return &chplan.Project{Input: quantile(), Projections: []chplan.Projection{
			{Expr: other, Alias: "Attributes"}, {Expr: value, Alias: "Value"},
		}}
	}
	count := func(input chplan.Node, having chplan.Expr) chplan.Node {
		return &chplan.Aggregate{
			Input: input, GroupBy: []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}}, GroupByAliases: []string{"Attributes"},
			AggFuncs: []chplan.AggFunc{{Fn: chplan.FnCount, Args: []chplan.Expr{value}, Alias: "Value"}}, Having: having,
		}
	}
	positive := &chplan.Binary{Op: chplan.OpGt, Left: value, Right: &chplan.LitFloat{}}
	for name, tc := range map[string]struct {
		plan  chplan.Node
		walks bool
	}{
		"counted":                          {count(quantile(), nil), false},
		"read by HAVING":                   {count(quantile(), positive), true},
		"projected and counted":            {count(project(&chplan.ColumnRef{Name: "Attributes"}), nil), false},
		"read by another projected column": {count(project(&chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{value}}), nil), true},
		"read by HAVING under a count":     {count(count(quantile(), positive), nil), true},
	} {
		if sql := emitQuantilesSQL(t, tc.plan); strings.Contains(sql, walk) != tc.walks {
			t.Errorf("%s: the statement walks the buckets: %v, want %v\nSQL: %s", name, !tc.walks, tc.walks, sql)
		}
	}
}

// TestEmitNativeQuantile_LevelsOutsideTheDomain pins the infinity a level
// outside [0, 1] answers, a level below 0 the negative one.
func TestEmitNativeQuantile_LevelsOutsideTheDomain(t *testing.T) {
	t.Parallel()

	single := func(phi float64) chplan.Node {
		plan := nativeQuantilesPlan().Histogram
		plan.Phi = phi
		return plan
	}
	for want, plan := range map[string]chplan.Node{
		"multiIf(-0.5 < 0, -inf, -0.5 > 1, inf, nan)": single(-0.5),
		"multiIf(1.5 < 0, -inf, 1.5 > 1, inf, nan)":   single(1.5),
		".2 < 0, -inf, ": nativeQuantilesPlan(
			chplan.HistogramQuantileLevel{Phi: -1, Label: "-1"}, chplan.HistogramQuantileLevel{Phi: 2, Label: "2"},
		),
	} {
		if sql := emitQuantilesSQL(t, plan); !strings.Contains(sql, want) {
			t.Errorf("statement has no %s\nSQL: %s", want, sql)
		}
	}
}
