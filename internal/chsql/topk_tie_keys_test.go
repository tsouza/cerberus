package chsql_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// TestEmitTopK_TieKeysFollowTheRank pins where a TopK's TieKeys land: after
// the value rank in the ORDER BY of a literal K, alone in the ORDER BY of a
// limitk, and after the rank in the row_number() window of a computed K.
func TestEmitTopK_TieKeysFollowTheRank(t *testing.T) {
	t.Parallel()

	closed := &chplan.Scan{Table: "samples", Columns: []string{"MetricName", "Attributes", "TimeUnix", "Value"}}
	value := &chplan.ColumnRef{Name: "Value"}
	tieKeys := []chplan.Expr{&chplan.ColumnRef{Name: "MetricName"}, &chplan.ColumnRef{Name: "Attributes"}}
	byStep := []chplan.Expr{&chplan.ColumnRef{Name: "TimeUnix"}}
	kExpr := &chplan.Scan{Table: "scalar_input", Roles: []chplan.Column{{Name: "k", Role: chplan.RoleValue}}}
	const input = "(SELECT `MetricName`, `Attributes`, `TimeUnix`, `Value` FROM `samples`)"

	cases := []struct {
		name string
		plan *chplan.TopK
		want string
	}{
		{
			name: "topk",
			plan: &chplan.TopK{Input: closed, K: 2, SortExpr: value, Desc: true, TieKeys: tieKeys, By: byStep},
			want: "SELECT * FROM (SELECT * FROM " + input + " ORDER BY `Value` DESC, `MetricName`, `Attributes` LIMIT 2 BY `TimeUnix`)",
		},
		{
			name: "bottomk",
			plan: &chplan.TopK{Input: closed, K: 3, SortExpr: value, TieKeys: tieKeys},
			want: "SELECT * FROM (SELECT * FROM " + input + " ORDER BY `Value`, `MetricName`, `Attributes` LIMIT 3)",
		},
		{
			name: "limitk",
			plan: &chplan.TopK{Input: closed, K: 1, Unordered: true, TieKeys: tieKeys, By: byStep},
			want: "SELECT * FROM (SELECT * FROM " + input + " ORDER BY `MetricName`, `Attributes` LIMIT 1 BY `TimeUnix`)",
		},
		{
			name: "series key",
			plan: &chplan.TopK{Input: closed, K: 2, SortExpr: value, Desc: true, TieKeys: []chplan.Expr{&chplan.ColumnRef{Name: chplan.SeriesKeyColumn}}, By: byStep},
			want: "SELECT * FROM (SELECT * FROM " + input + " ORDER BY `Value` DESC, `_series_key` LIMIT 2 BY `TimeUnix`)",
		},
		{
			name: "computed K",
			plan: &chplan.TopK{Input: closed, KExpr: kExpr, SortExpr: value, Desc: true, TieKeys: tieKeys, By: byStep},
			want: "SELECT * EXCEPT (`_rn`) FROM (SELECT *, row_number() OVER (PARTITION BY `TimeUnix` ORDER BY `Value` DESC, `MetricName`, `Attributes`) AS `_rn` FROM " + input + ") WHERE toFloat64(`_rn`) <= (SELECT toFloat64(`k`) FROM (SELECT * FROM `scalar_input`) LIMIT 1)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, _, err := chsql.Emit(context.Background(), tc.plan)
			if err != nil {
				t.Fatalf("Emit: %v", err)
			}
			if got != tc.want {
				t.Errorf("SQL:\n got %s\nwant %s", got, tc.want)
			}
		})
	}
}

// TestEmitSeriesKey pins how the two grid nodes render a SeriesKey: their
// per-series level becomes a frame holding the anchor axis and the grid as
// two arrays, which a dense_rank over the key's Order columns ranks once per
// series before the frame's ARRAY JOIN explodes it, carrying `_series_key`
// onto every row. The stale resample ranks after its MergeName merge, so the
// merged series are the ones ranked, and a grid with Recollapse ranks the
// recollapsed series. A grid node without a SeriesKey renders no window.
func TestEmitSeriesKey(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(10 * time.Minute)
	samples := &chplan.Scan{Table: "samples", Columns: []string{"MetricName", "Attributes", "TimeUnix", "Value"}, Roles: []chplan.Column{
		{Name: "MetricName", Role: chplan.RoleMetricName},
		{Name: "Attributes", Role: chplan.RoleAttributes},
		{Name: "TimeUnix", Role: chplan.RoleTimestamp},
		{Name: "Value", Role: chplan.RoleValue},
	}}
	grid := func(key *chplan.SeriesKey, recollapse []chplan.Projection) *chplan.RangeWindowGridNative {
		return &chplan.RangeWindowGridNative{
			Input: samples, Func: "rate", Range: 5 * time.Minute, Step: time.Minute, Start: start, End: end,
			TimestampColumn: "TimeUnix", ValueColumn: "Value",
			GroupBy:    []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
			SeriesKey:  key,
			Recollapse: recollapse,
		}
	}
	resample := func(key *chplan.SeriesKey, merge chplan.Expr) *chplan.RangeWindowStaleResample {
		return &chplan.RangeWindowStaleResample{
			Input: samples, Step: time.Minute, Lookback: 5 * time.Minute, Start: start, End: end,
			MergeName: merge, SeriesKey: key,
		}
	}
	const rank = "dense_rank() OVER (ORDER BY "

	cases := []struct {
		name string
		plan chplan.Node
		want []string // fragments, in the order they must appear
	}{
		{
			name: "grid ranks its per-series level",
			plan: grid(&chplan.SeriesKey{Order: []string{"Attributes"}}, nil),
			want: []string{
				"SELECT `Attributes`, toDateTime64(`_series_row_0`, 9) AS `anchor_ts`, ",
				"toFloat64(assumeNotNull(`_series_row_1`)) AS `Value`, `_series_key` FROM (SELECT *, " + rank + "`Attributes`) AS `_series_key` FROM (SELECT `Attributes`, `grid_ts` AS `_series_rows_0`, `grid` AS `_series_rows_1` FROM ",
				"GROUP BY `Attributes`))) ARRAY JOIN `_series_rows_0` AS `_series_row_0`, `_series_rows_1` AS `_series_row_1` WHERE `_series_row_1` IS NOT NULL",
			},
		},
		{
			name: "grid ranks its recollapsed series",
			plan: grid(&chplan.SeriesKey{Order: []string{"Attributes"}}, []chplan.Projection{{
				Expr:  &chplan.FuncCall{Fn: chplan.FnMapSort, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}}},
				Alias: "Attributes",
			}}),
			want: []string{
				"FROM (SELECT *, " + rank + "`Attributes`) AS `_series_key` FROM (SELECT `shaped_key_0` AS `Attributes`, `grid_ts` AS `_series_rows_0`",
				"mapSort(`Attributes`) AS `shaped_key_0`",
				"GROUP BY `shaped_key_0`))) ARRAY JOIN `_series_rows_0` AS `_series_row_0`",
			},
		},
		{
			name: "resample ranks its series",
			plan: resample(&chplan.SeriesKey{Order: []string{"MetricName", "Attributes"}}, nil),
			want: []string{
				"`Value`, `_series_key` FROM (SELECT *, " + rank + "`MetricName`, `Attributes`) AS `_series_key` FROM (SELECT `MetricName`, `Attributes`, `grid_ts` AS `_series_rows_0`, `grid` AS `_series_rows_1` FROM ",
				"GROUP BY `MetricName`, `Attributes`))) ARRAY JOIN `_series_rows_0` AS `_series_row_0`, `_series_rows_1` AS `_series_row_1`",
			},
		},
		{
			name: "resample ranks the merged series",
			plan: resample(&chplan.SeriesKey{Order: []string{"MetricName", "Attributes"}}, &chplan.FuncCall{Fn: chplan.FnLower, Args: []chplan.Expr{&chplan.ColumnRef{Name: "MetricName"}}}),
			want: []string{
				"FROM (SELECT *, " + rank + "`MetricName`, `Attributes`) AS `_series_key` FROM (SELECT `MetricName`, `Attributes`, `grid_ts` AS `_series_rows_0`, `grid` AS `_series_rows_1` FROM (SELECT `merged_name` AS `MetricName`",
				"ARRAY JOIN `_series_rows_0`",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, _, err := chsql.Emit(context.Background(), tc.plan)
			if err != nil {
				t.Fatalf("Emit: %v", err)
			}
			rest := got
			for _, fragment := range tc.want {
				i := strings.Index(rest, fragment)
				if i < 0 {
					t.Fatalf("SQL lacks %q after the previous fragment:\n%s", fragment, got)
				}
				rest = rest[i+len(fragment):]
			}
			if strings.Count(got, "dense_rank") != 1 {
				t.Errorf("SQL renders %d dense_rank windows, want 1:\n%s", strings.Count(got, "dense_rank"), got)
			}
		})
	}

	for _, plan := range []chplan.Node{grid(nil, nil), resample(nil, nil)} {
		got, _, err := chsql.Emit(context.Background(), plan)
		if err != nil {
			t.Fatalf("Emit: %v", err)
		}
		if strings.Contains(got, "dense_rank") || strings.Contains(got, chplan.SeriesKeyColumn) {
			t.Errorf("grid node without a SeriesKey renders one:\n%s", got)
		}
	}
}
