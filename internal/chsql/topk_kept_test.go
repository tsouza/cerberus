package chsql_test

import (
	"context"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// groupArraySortedMaxLimit is the largest parameter ClickHouse's
// groupArraySorted accepts.
const groupArraySortedMaxLimit = 1<<24 - 1

// TestEmitTopK_KeptRowsForm pins which literal-K TopKs render as the
// bounded groupArraySorted selection and which keep the ORDER BY … LIMIT K
// BY form, and the exact tuple the kept form ranks: the value rank
// (negated for topk, absent for limitk), then the TieKeys, then the other
// columns, each read back from its own tuple position.
func TestEmitTopK_KeptRowsForm(t *testing.T) {
	t.Parallel()

	closed := &chplan.Scan{Table: "samples", Columns: []string{"MetricName", "Attributes", "TimeUnix", "Value"}}
	open := &chplan.Scan{Table: "samples"}
	value := &chplan.ColumnRef{Name: "Value"}
	tieKeys := []chplan.Expr{&chplan.ColumnRef{Name: "MetricName"}, &chplan.ColumnRef{Name: "Attributes"}}
	byStep := []chplan.Expr{&chplan.ColumnRef{Name: "TimeUnix"}}
	const keptRead = "SELECT `_topk_row`.2 AS `MetricName`, `_topk_row`.3 AS `Attributes`, `_topk_row`.4 AS `TimeUnix`, `_topk_row`.5 AS `Value` FROM (SELECT groupArraySorted("

	cases := []struct {
		name string
		plan *chplan.TopK
		want string
	}{
		{
			name: "topk ranks the negated value",
			plan: &chplan.TopK{Input: closed, K: 2, SortExpr: value, Desc: true, TieKeys: tieKeys, By: byStep},
			want: keptRead + "2)((-(`Value`), `MetricName`, `Attributes`, `TimeUnix`, `Value`)) AS `_topk_rows` FROM (SELECT `MetricName`, `Attributes`, `TimeUnix`, `Value` FROM `samples`) GROUP BY `TimeUnix`) ARRAY JOIN `_topk_rows` AS `_topk_row`",
		},
		{
			name: "bottomk ranks the value",
			plan: &chplan.TopK{Input: closed, K: 3, SortExpr: value, TieKeys: tieKeys},
			want: keptRead + "3)((`Value`, `MetricName`, `Attributes`, `TimeUnix`, `Value`)) AS `_topk_rows` FROM (SELECT `MetricName`, `Attributes`, `TimeUnix`, `Value` FROM `samples`)) ARRAY JOIN `_topk_rows` AS `_topk_row`",
		},
		{
			name: "limitk ranks the tie keys alone",
			plan: &chplan.TopK{Input: closed, K: 1, Unordered: true, TieKeys: tieKeys, By: byStep},
			want: "SELECT `_topk_row`.1 AS `MetricName`, `_topk_row`.2 AS `Attributes`, `_topk_row`.3 AS `TimeUnix`, `_topk_row`.4 AS `Value` FROM (SELECT groupArraySorted(1)((`MetricName`, `Attributes`, `TimeUnix`, `Value`)) AS `_topk_rows` FROM (SELECT `MetricName`, `Attributes`, `TimeUnix`, `Value` FROM `samples`) GROUP BY `TimeUnix`) ARRAY JOIN `_topk_rows` AS `_topk_row`",
		},
		{
			name: "largest K groupArraySorted accepts",
			plan: &chplan.TopK{Input: closed, K: groupArraySortedMaxLimit, SortExpr: value, TieKeys: tieKeys},
			want: keptRead + "16777215)((`Value`, `MetricName`, `Attributes`, `TimeUnix`, `Value`)) AS `_topk_rows` FROM (SELECT `MetricName`, `Attributes`, `TimeUnix`, `Value` FROM `samples`)) ARRAY JOIN `_topk_rows` AS `_topk_row`",
		},
		{
			name: "K above groupArraySorted's bound sorts",
			plan: &chplan.TopK{Input: closed, K: groupArraySortedMaxLimit + 1, SortExpr: value, TieKeys: tieKeys},
			want: "SELECT * FROM (SELECT * FROM (SELECT `MetricName`, `Attributes`, `TimeUnix`, `Value` FROM `samples`) ORDER BY `Value`, `MetricName`, `Attributes` LIMIT 16777216)",
		},
		{
			name: "open row type sorts",
			plan: &chplan.TopK{Input: open, K: 2, SortExpr: value, Desc: true, TieKeys: tieKeys, By: byStep},
			want: "SELECT * FROM (SELECT * FROM (SELECT * FROM `samples`) ORDER BY `Value` DESC, `MetricName`, `Attributes` LIMIT 2 BY `TimeUnix`)",
		},
		{
			name: "no tie keys sorts",
			plan: &chplan.TopK{Input: closed, K: 2, SortExpr: value, Desc: true, By: byStep},
			want: "SELECT * FROM (SELECT * FROM (SELECT `MetricName`, `Attributes`, `TimeUnix`, `Value` FROM `samples`) ORDER BY `Value` DESC LIMIT 2 BY `TimeUnix`)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sql, _, err := chsql.Emit(context.Background(), tc.plan)
			if err != nil {
				t.Fatalf("Emit: %v", err)
			}
			if sql != tc.want {
				t.Errorf("Emit:\n got %s\nwant %s", sql, tc.want)
			}
		})
	}
}

// TestEmitTopK_KeptRowsFormProjectsColumns pins that an explicit Columns
// list is read back from the tuple, in its own order, and that a TieKeys
// column outside that list still ranks.
func TestEmitTopK_KeptRowsFormProjectsColumns(t *testing.T) {
	t.Parallel()

	plan := &chplan.TopK{
		Input:    &chplan.Scan{Table: "samples", Columns: []string{"MetricName", "Attributes", "TimeUnix", "Value"}},
		K:        2,
		SortExpr: &chplan.ColumnRef{Name: "Value"},
		TieKeys:  []chplan.Expr{&chplan.ColumnRef{Name: "MetricName"}, &chplan.ColumnRef{Name: "Attributes"}},
		Columns:  []string{"Value", "Attributes"},
	}
	sql, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	const want = "SELECT `_topk_row`.4 AS `Value`, `_topk_row`.3 AS `Attributes` FROM (SELECT groupArraySorted(2)((`Value`, `MetricName`, `Attributes`, `Value`))"
	if !strings.HasPrefix(sql, want) {
		t.Errorf("Emit:\n got %s\nwant prefix %s", sql, want)
	}
}
