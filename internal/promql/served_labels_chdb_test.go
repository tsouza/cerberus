//go:build chdb

package promql

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/chsqltest"
)

// TestServedLabelPairsExpr_ChDB_MatchesHandlerLabelSet executes
// servedLabelPairsExpr over stored label sets and metric names whose served
// form differs from the stored one, and requires exactly the pairs of
// format.NormalizeLabelMap(format.WithMetricName(labels, name)), the label
// set the handler answers.
func TestServedLabelPairsExpr_ChDB_MatchesHandlerLabelSet(t *testing.T) {
	db := chsqltest.OpenIsolatedChDB(t)
	for _, c := range []struct {
		name   string
		labels map[string]string
		metric string
	}{
		{"dotted names", map[string]string{"x.y": "1", "x_a": "2"}, "m"},
		{"dotted name beside its served form", map[string]string{"x.y": "1", "x_y": "9"}, "m"},
		{"two rewrites of one served form", map[string]string{"a.b": "1", "a-b": "2"}, "m"},
		{"leading digit", map[string]string{"1abc": "1", "Zed": "2"}, "m"},
		{"multibyte name", map[string]string{"é": "1"}, "m"},
		{"empty name", map[string]string{"": "1", "k": "2"}, "m"},
		{"dotted metric name", map[string]string{"k": "1"}, "a.b"},
		{"metric name outside the grammar", map[string]string{"k": "1"}, "foo-bar"},
		{"no metric name", map[string]string{"k": "1"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := chsql.NewBuilder()
			if err := b.Expr(servedLabelPairsExpr(&chplan.ColumnRef{Name: "m"}, &chplan.ColumnRef{Name: "n"})); err != nil {
				t.Fatal(err)
			}
			keys := slices.Sorted(maps.Keys(c.labels))
			stored := make([]string, 0, 2*len(keys))
			args := slices.Clone(b.Args())
			for _, k := range keys {
				stored = append(stored, "?", "?")
				args = append(args, k, c.labels[k])
			}
			args = append(args, c.metric)
			query := "SELECT toString(" + b.String() + ") FROM (SELECT CAST(map(" + strings.Join(stored, ", ") +
				"), 'Map(String, String)') AS m, ? AS n)"
			var got string
			if err := db.QueryRow(query, args...).Scan(&got); err != nil {
				t.Fatalf("%v\n%s", err, query)
			}
			want := format.NormalizeLabelMap(format.WithMetricName(c.labels, c.metric))
			pairs := make([]string, 0, len(want))
			for _, k := range slices.Sorted(maps.Keys(want)) {
				pairs = append(pairs, "('"+k+"','"+want[k]+"')")
			}
			if wantText := "[" + strings.Join(pairs, ",") + "]"; got != wantText {
				t.Fatalf("served pairs %s, want %s", got, wantText)
			}
		})
	}
}
