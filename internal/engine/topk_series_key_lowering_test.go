package engine_test

import (
	"context"
	"slices"
	"testing"

	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/optimizer"
)

// TestRangeTopKSeriesKey_RealLowerings pins which range topk, bottomk and
// limitk shapes break ties on a grid node's per-series key, over what
// production lowers on the ClickHouse floor and the latest supported
// version.
//
// A TopK whose input is a native grid node, reached through a Filter or a
// Project that passes the tie columns through by name or as a constant,
// asks the grid node for a SeriesKey over its tie columns and orders ties
// by `_series_key` alone, keeping the key out of its own output. Every
// other input — one that changes labels (label_replace, an aggregation, a
// binary operator between two vectors), a union of temporality arms, a
// window over raw samples — keeps the label-set tie keys, as does every
// instant TopK.
func TestRangeTopKSeriesKey_RealLowerings(t *testing.T) {
	keyed := []struct {
		name, query string
		order       []string
	}{
		{"topk over a classic bucket rate", `topk(1000, rate(perf_bucket[5m]))`, []string{"Attributes"}},
		{"topk by le under histogram_quantile", `histogram_quantile(0.9, topk by (le) (1000, rate(perf_bucket[5m])))`, []string{"Attributes"}},
		{"bottomk over a selector", `bottomk(100, http_requests_total)`, []string{"MetricName", "Attributes"}},
		{"limitk over a selector", `limitk(2, http_requests_total)`, []string{"MetricName", "Attributes"}},
		{"computed K over a selector", `topk(scalar(count(up)), http_requests_total)`, []string{"MetricName", "Attributes"}},
		{"selector with offset", `topk(2, http_requests_total offset 5m)`, []string{"MetricName", "Attributes"}},
		{"scalar binop dropping the name", `topk(2, http_requests_total * 2)`, []string{"Attributes"}},
		{"scalar binop over a bucket rate", `topk(2, rate(perf_bucket[5m]) * 2)`, []string{"Attributes"}},
	}
	fallback := []struct {
		name, query string
	}{
		{"label_replace", `topk(2, label_replace(http_requests_total, "x", "$1", "code", "(.*)"))`},
		{"aggregation", `topk(2, sum by (code) (rate(http_requests_total[5m])))`},
		{"binop between vectors", `topk(2, http_requests_total / on(code) group_left http_errors_total)`},
		{"union of temporality arms", `topk(2, rate(http_requests_total[5m]))`},
		{"window over raw samples", `topk(2, sum_over_time(http_requests_total[5m]))`},
	}
	for _, server := range []chopt.Version{{Major: 26, Minor: 3, Patch: 77}, {Major: 26, Minor: 8, Patch: 47}} {
		lowerers, _ := adaptiveDispatch(t, server)
		for _, tc := range keyed {
			t.Run(server.String()+"/"+tc.name, func(t *testing.T) {
				plan := optimizer.Default().Run(context.Background(), lowerPromQLWith(t, lowerers, tc.query, true))
				topk, keys := topKAndSeriesKeys(t, plan)
				if len(topk.TieKeys) != 1 || !topk.TieKeys[0].Equal(&chplan.ColumnRef{Name: chplan.SeriesKeyColumn}) {
					t.Fatalf("TieKeys = %v, want [%s]", topk.TieKeys, chplan.SeriesKeyColumn)
				}
				if len(keys) != 1 || !slices.Equal(keys[0].Order, tc.order) {
					t.Fatalf("grid SeriesKeys = %v, want one ordered by %v", keys, tc.order)
				}
				if len(topk.Columns) == 0 || slices.Contains(topk.Columns, chplan.SeriesKeyColumn) {
					t.Fatalf("TopK Columns = %v, want an explicit list without %s", topk.Columns, chplan.SeriesKeyColumn)
				}
				if _, _, err := chsql.Emit(context.Background(), plan); err != nil {
					t.Fatalf("Emit: %v", err)
				}
			})
		}
		for _, tc := range fallback {
			for _, rangeQuery := range []bool{true, false} {
				mode := "instant"
				if rangeQuery {
					mode = "range"
				}
				t.Run(server.String()+"/"+tc.name+"/"+mode, func(t *testing.T) {
					plan := optimizer.Default().Run(context.Background(), lowerPromQLWith(t, lowerers, tc.query, rangeQuery))
					topk, keys := topKAndSeriesKeys(t, plan)
					if len(keys) != 0 {
						t.Fatalf("grid SeriesKeys = %v, want none", keys)
					}
					for _, key := range topk.TieKeys {
						if key.Equal(&chplan.ColumnRef{Name: chplan.SeriesKeyColumn}) {
							t.Fatalf("TieKeys = %v, want the label-set keys", topk.TieKeys)
						}
					}
					if len(topk.TieKeys) == 0 {
						t.Fatalf("TopK has no TieKeys")
					}
				})
			}
		}
		t.Run(server.String()+"/instant selector", func(t *testing.T) {
			plan := optimizer.Default().Run(context.Background(), lowerPromQLWith(t, lowerers, `bottomk(100, http_requests_total)`, false))
			topk, keys := topKAndSeriesKeys(t, plan)
			if len(keys) != 0 || !topk.TieKeys[len(topk.TieKeys)-1].Equal(&chplan.ColumnRef{Name: "Attributes"}) {
				t.Fatalf("instant TopK: TieKeys %v, SeriesKeys %v; want the label-set keys and none", topk.TieKeys, keys)
			}
		})
	}
}

// topKAndSeriesKeys returns plan's one TopK and every SeriesKey a grid node
// in plan carries.
func topKAndSeriesKeys(t *testing.T, plan chplan.Node) (*chplan.TopK, []*chplan.SeriesKey) {
	t.Helper()
	var topks []*chplan.TopK
	var keys []*chplan.SeriesKey
	chplan.WalkDeep(plan, func(n chplan.Node) bool {
		switch v := n.(type) {
		case *chplan.TopK:
			topks = append(topks, v)
		case *chplan.RangeWindowGridNative:
			if v.SeriesKey != nil {
				keys = append(keys, v.SeriesKey)
			}
		case *chplan.RangeWindowStaleResample:
			if v.SeriesKey != nil {
				keys = append(keys, v.SeriesKey)
			}
		}
		return true
	})
	if len(topks) != 1 {
		t.Fatalf("plan has %d TopK nodes, want 1", len(topks))
	}
	return topks[0], keys
}
