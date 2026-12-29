//go:build chdb_agpl_oracle

package logql

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/logql"
)

// groupedPlace is a place the records of a stream hold a label in.
type groupedPlace struct {
	name, label string
	values      [2]string
	// put stores the label with value in r.
	put func(r *labelStateRow, value string)
	// named is set where a series has the label only for an aggregation that
	// groups by its name: cerberus answers no other structured metadata.
	named bool
}

func inStream(key string) func(*labelStateRow, string) {
	return func(r *labelStateRow, value string) { r.resource[key] = value }
}

func inMetadata(key string) func(*labelStateRow, string) {
	return func(r *labelStateRow, value string) { r.metadata = map[string]string{key: value} }
}

func inLine(key string) func(*labelStateRow, string) {
	return func(r *labelStateRow, value string) { r.line += " " + key + "=" + value }
}

var groupedPlaces = []groupedPlace{
	{name: "plain", label: "k8s_pod_name", values: [2]string{"a", "b"}, put: inStream("k8s_pod_name")},
	{name: "dotted", label: "k8s_pod_name", values: [2]string{"a", "b"}, put: inStream("k8s.pod.name")},
	{name: "metadata", label: "k8s_pod_name", values: [2]string{"a", "b"}, put: inMetadata("k8s_pod_name"), named: true},
	{name: "dotted metadata", label: "k8s_pod_name", values: [2]string{"a", "b"}, put: inMetadata("k8s.pod.name"), named: true},
	{name: "parsed", label: "k8s_pod_name", values: [2]string{"a", "b"}, put: inLine("k8s_pod_name")},
	{name: "unwrapped", label: "n", values: [2]string{"0", "0"}, put: func(*labelStateRow, string) {}},
	{name: "level", label: DetectedLevelLabel, values: [2]string{"info", "error"}, put: func(r *labelStateRow, value string) {
		r.severity, r.level = value, value
	}},
}

// innerGroupings are the groupings of the range aggregation. In them and in
// [outerGroupings] LABEL is the label the records hold.
var innerGroupings = []string{``, `by (LABEL, method)`, `by (method)`, `without (method)`, `without (LABEL)`, `without (env, status)`}

// outerGrouping is what reads the labels of a range aggregation, IN.
type outerGrouping struct {
	text string
	// named is set where each range aggregation is under a grouping by LABEL.
	named bool
}

// outerGroupings are the readers that name labels. A grouping of anything but a
// range aggregation answers an error (#5059, #5126).
var outerGroupings = []outerGrouping{
	{text: `IN`},
	{text: `max by (LABEL) (IN)`, named: true},
	{text: `sum by (LABEL) (IN)`, named: true},
	{text: `count by (LABEL, env) (IN)`, named: true},
	{text: `max by (LABEL) (IN > 3)`, named: true},
	{text: `max without (LABEL) (IN)`},
	{text: `max without (method) (IN)`},
	{text: `count(IN)`},
	{text: `topk by (LABEL) (1, IN)`, named: true},
	{text: `topk by (method) (1, IN)`},
	{text: `topk without (LABEL) (1, IN)`},
	{text: `label_replace(IN, "x", "$1", "LABEL", "(.*)")`, named: true},
	{text: `IN / on (LABEL, method, status, env) IN`, named: true},
	{text: `IN / on (LABEL) group_left () max by (LABEL) (IN)`, named: true},
	{text: `sum(IN / on (LABEL, method, status, env) group_left () max by (LABEL, method, status, env) (IN))`, named: true},
	{text: `max by (LABEL) (IN) / on (LABEL) group_right () IN`, named: true},
	{text: `IN / on (env) group_left (LABEL) topk(1, IN)`},
	{text: `IN / ignoring (LABEL) group_left () max without (LABEL) (IN)`},
	{text: `IN / ignoring (method, status, n) group_left () max without (method, status, n) (IN)`},
	{text: `IN and on (LABEL) (max by (LABEL) (IN) > 5)`, named: true},
	{text: `IN unless ignoring (method, status) (max without (method, status) (IN) > 5)`},
}

// Every query takes the lane too long: it runs one in groupingMatrixStep, which
// each reader, each grouping and each place meet in turn.
const groupingMatrixStep = 4

// TestGroupingOfGroupedRangeMatchesReference crosses every grouping of a range
// aggregation with what reads its series and where a record holds the label they
// name, and requires the reference engine's own answers.
func TestGroupingOfGroupedRangeMatchesReference(t *testing.T) {
	db := labelStateTable(t)
	at := time.Unix(0, referenceTime)
	end := at.Add(30 * time.Second)
	for p, place := range groupedPlaces {
		t.Run(place.name, func(t *testing.T) {
			var rows []labelStateRow
			var streams []oracle.Stream
			for i := range 8 {
				// The values double, so that no two series tie.
				r := webRow(fmt.Sprintf("n=%d method=m%d status=s%d", 1<<i, i%2, i/4), "info", nil)
				place.put(&r, place.values[i/2%2])
				rows = append(rows, r)
				lbls := r.stream().Map()
				maps.Copy(lbls, r.structured().Map())
				streams = append(streams, oracle.Stream{Labels: lbls, Entries: []oracle.Entry{{TMillis: at.UnixMilli(), Line: r.line}}})
			}
			if _, err := db.Exec("TRUNCATE TABLE otel_logs"); err != nil {
				t.Fatalf("truncate: %v", err)
			}
			insertLabelStateRows(t, db, rows)
			asked := 0
			for o, outer := range outerGroupings {
				if place.named && !outer.named {
					continue
				}
				var queries []string
				var want [][]string
				for i, inner := range innerGroupings {
					if (p+o+i)%groupingMatrixStep != 0 {
						continue
					}
					q := strings.NewReplacer(
						"IN", `max_over_time({job="web"} | logfmt | unwrap n | __error__="" [5m]) `+inner,
					).Replace(outer.text)
					q = strings.ReplaceAll(q, "LABEL", place.label)
					answer, err := oracle.Evaluate(t, streams, oracle.Query{Expr: q, Start: end, End: end})
					if err != nil {
						// The reference refuses two series of one match group.
						continue
					}
					var series []string
					for _, s := range answer {
						series = append(series, answerText("", fmt.Sprint(s.Value), s.Labels))
					}
					slices.Sort(series)
					queries, want = append(queries, q), append(want, series)
				}
				if len(queries) == 0 {
					continue
				}
				asked += len(queries)
				for i, got := range matrixSeries(t, db, 0, queries) {
					if !slices.Equal(got, want[i]) {
						t.Errorf("%s\n%s", queries[i], lineDifference(got, want[i]))
					}
				}
			}
			if asked == 0 {
				t.Error("the reference answers no query")
			}
		})
	}
}
