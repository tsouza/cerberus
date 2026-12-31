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

// outerGroupings are the readers that name labels.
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
	{text: `sum by (LABEL) (IN * 2)`, named: true},
	{text: `max without (LABEL) (2 / IN)`},
	{text: `max by (LABEL, env) (topk(3, IN))`, named: true},
	{text: `count by (LABEL) (sort(IN))`, named: true},
	{text: `max by (LABEL) (sum by (LABEL, method) (IN))`, named: true},
	{text: `sum without (LABEL) (max without (method) (IN))`},
	{text: `sum by (x, LABEL) (label_replace(IN, "x", "$1", "LABEL", "(.*)"))`, named: true},
	{text: `max by (LABEL) (IN / on (LABEL, method, status, env) IN)`, named: true},
	{text: `sum by (LABEL) (IN and on (LABEL) (max by (LABEL) (IN) > 5))`, named: true},
}

// engineSeries is the answer of the reference engine for q over rows, the
// structured metadata as labels of the stream.
func engineSeries(t *testing.T, q string, rows []labelStateRow) ([]string, error) {
	t.Helper()
	at := time.Unix(0, referenceTime)
	end := at.Add(30 * time.Second)
	var streams []oracle.Stream
	for _, r := range rows {
		lbls := r.stream().Map()
		maps.Copy(lbls, r.structured().Map())
		streams = append(streams, oracle.Stream{Labels: lbls, Entries: []oracle.Entry{{TMillis: at.UnixMilli(), Line: r.line}}})
	}
	answer, err := oracle.Evaluate(t, streams, oracle.Query{Expr: q, Start: end, End: end})
	if err != nil {
		return nil, err
	}
	var series []string
	for _, s := range answer {
		series = append(series, answerText("", fmt.Sprint(s.Value), s.Labels))
	}
	slices.Sort(series)
	return series, nil
}

// Every query takes the lane too long: it runs one in groupingMatrixStep, which
// each reader, each grouping and each place meet in turn.
const groupingMatrixStep = 4

// TestGroupingOfGroupedRangeMatchesReference crosses every grouping of a range
// aggregation with what reads its series and where a record holds the label they
// name, and requires the reference engine's own answers.
func TestGroupingOfGroupedRangeMatchesReference(t *testing.T) {
	db := labelStateTable(t)
	for p, place := range groupedPlaces {
		t.Run(place.name, func(t *testing.T) {
			var rows []labelStateRow
			for i := range 8 {
				// The values double, so that no two series tie.
				r := webRow(fmt.Sprintf("n=%d method=m%d status=s%d", 1<<i, i%2, i/4), "info", nil)
				place.put(&r, place.values[i/2%2])
				rows = append(rows, r)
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
					series, err := engineSeries(t, q, rows)
					if err != nil {
						// The reference refuses two series of one match group.
						continue
					}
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

// TestOperandsKeepTheirSeries: a `sum` around a vector match reads no label, but
// the match reads those of its operands, whose series stay apart.
func TestOperandsKeepTheirSeries(t *testing.T) {
	const rng = `rate({job="web"} | logfmt [5m])`
	row := func(method, status, id string) labelStateRow {
		return webRow(`method=`+method+` status=`+status+` id=`+id, "info", nil)
	}
	requireEngineSeries(t, []labelStateRow{row("get", "200", "1"), row("get", "200", "2"), row("put", "200", "3"), row("put", "500", "4")}, [][2]string{
		// The two series of a group are a half each.
		{`sum(` + rng + ` / on (method, status) group_left () sum by (method, status) (` + rng + `))`, `{} "" 3`},
		{`count(` + rng + ` and on (id) (sum by (id) (` + rng + `) > 0))`, `{} "" 4`},
	})
}

// TestVectorMatchReadsDottedLabels: a label that the stream stores under a dotted
// key is the one an `ignoring (...)` leaves out and a `group_left (...)` takes.
func TestVectorMatchReadsDottedLabels(t *testing.T) {
	row := func(pod, node string) labelStateRow {
		return webRow(`x`, "info", map[string]string{"k8s.pod.name": pod, "k8s.node.name": node})
	}
	const rng = `count_over_time({job="web"}[5m])`
	const labels = `detected_level="info", env="prod", job="web"`
	requireEngineSeries(t, []labelStateRow{row("a", "n"), row("a", "n"), row("b", "n")}, [][2]string{
		{
			rng + ` / ignoring (k8s_pod_name) group_left () max without (k8s_pod_name) (` + rng + `)`,
			`{` + labels + `, k8s_node_name="n", k8s_pod_name="a"} "" 1` + "\n" + `{` + labels + `, k8s_node_name="n", k8s_pod_name="b"} "" 0.5`,
		},
		{
			`sum by (job) (` + rng + `) / on (job) group_left (k8s_pod_name) topk(1, ` + rng + `)`,
			`{job="web", k8s_pod_name="a"} "" 1.5`,
		},
	})
}

// TestUnwrappedLabelIsNoLabelOfTheSeries: the series of an unwrap do not have
// the label it unwraps. A `by` that names it still has it where the reference
// groups while it reads the line: in the range aggregation's own grouping, and in
// a `sum` of `sum_over_time`.
func TestUnwrappedLabelIsNoLabelOfTheSeries(t *testing.T) {
	row := func(status, method string) labelStateRow {
		return webRow(`status=`+status+` method=`+method, "info", nil)
	}
	const unwrap = `sum_over_time({job="web"} | logfmt | unwrap status [5m])`
	const labels = `detected_level="info", env="prod", job="web"`
	requireEngineSeries(t, []labelStateRow{row("200", "get"), row("300", "get"), row("400", "put")}, [][2]string{
		{`max by (status) (` + unwrap + `)`, `{} "" 500`},
		{`sum by (status, method) (` + unwrap + `)`, `{method="get", status="200"} "" 200` + "\n" + `{method="get", status="300"} "" 300` + "\n" + `{method="put", status="400"} "" 400`},
		{`sum by (status) (` + unwrap + ` > 0)`, `{} "" 900`},
		{`max without (status) (` + unwrap + `)`, `{` + labels + `, method="get"} "" 500` + "\n" + `{` + labels + `, method="put"} "" 400`},
		{`topk by (status) (1, ` + unwrap + `)`, `{` + labels + `, method="get"} "" 500`},
		{`sum by (method) (` + unwrap + `) / on (status, method) sum by (method) (` + unwrap + `)`, `{method="get"} "" 1` + "\n" + `{method="put"} "" 1`},
		{`count(` + unwrap + ` and on (status) vector(1))`, `{} "" 2`},
		{`max by (status) (max_over_time({job="web"} | logfmt | unwrap status [5m]) by (status, method))`, `{status="200"} "" 200` + "\n" + `{status="300"} "" 300` + "\n" + `{status="400"} "" 400`},
	})
}

// TestReadersInsideReadersNameLabels: a reader by name inside another leaves the
// series the labels that the outer one names, here one of the metadata.
func TestReadersInsideReadersNameLabels(t *testing.T) {
	row := func(env, pod string) labelStateRow {
		r := webRow(`x`, "info", map[string]string{"env": env})
		r.metadata = map[string]string{"k8s.pod.name": pod}
		return r
	}
	const rng = `count_over_time({job="web"}[5m])`
	const labels = `detected_level="info", env="dev", job="web"`
	requireEngineSeries(t, []labelStateRow{row("dev", "a"), row("dev", "a"), row("dev", "b")}, [][2]string{
		{
			`topk by (k8s_pod_name) (1, label_replace(` + rng + `, "x", "$1", "env", "(.*)"))`,
			`{` + labels + `, k8s_pod_name="a", x="dev"} "" 2` + "\n" + `{` + labels + `, k8s_pod_name="b", x="dev"} "" 1`,
		},
		{
			`topk by (k8s_pod_name) (1, ` + rng + ` / on (env) group_left () sum by (env) (` + rng + `) * 3)`,
			`{` + labels + `, k8s_pod_name="a"} "" 2` + "\n" + `{` + labels + `, k8s_pod_name="b"} "" 1`,
		},
		{
			`label_replace(label_replace(` + rng + `, "x", "$1", "env", "(.*)"), "y", "$1", "k8s_pod_name", "(.*)")`,
			`{` + labels + `, k8s_pod_name="a", x="dev", y="a"} "" 2` + "\n" + `{` + labels + `, k8s_pod_name="b", x="dev", y="b"} "" 1`,
		},
	})
}

// TestSelectedLabelIsReadWhereTheRecordHoldsIt: a matcher tells that the stream
// has a label only where it rejects the empty value.
func TestSelectedLabelIsReadWhereTheRecordHoldsIt(t *testing.T) {
	inStream := webRow(`x`, "info", map[string]string{"app.zone": "a"})
	inMetadata := webRow(`x`, "info", nil)
	inMetadata.metadata = map[string]string{"app.zone": "b"}
	rows := []labelStateRow{inStream, inStream, inMetadata}
	const a, b = `{app_zone="a"} "" 2`, `{app_zone="b"} "" 1`
	var cases [][2]string
	for selector, want := range map[string]string{
		`{job="web"}`:                    a + "\n" + b,
		`{job="web", app_zone=~".*"}`:    a + "\n" + b,
		`{job="web", app_zone!="other"}`: a + "\n" + b,
	} {
		cases = append(cases, [2]string{`max by (app_zone) (count_over_time(` + selector + `[5m]))`, want})
	}
	requireEngineSeries(t, rows, cases)
	for _, selector := range []string{`{job="web", app_zone="a"}`, `{job="web", app_zone!=""}`, `{job="web", app_zone=~".+"}`} {
		requireEngineSeries(t, rows[:2], [][2]string{{`max by (app_zone) (count_over_time(` + selector + `[5m]))`, a}})
	}
}

// TestLabelsBesideTheStoredOnes: a label read by name does not come back after a
// stage dropped it, and what only the metadata holds is found where it is kept.
func TestLabelsBesideTheStoredOnes(t *testing.T) {
	row := func(pod string) labelStateRow {
		r := webRow(`x`, "info", nil)
		r.metadata = map[string]string{"app.zone": pod}
		return r
	}
	const dropped = `count_over_time({job="web"} | drop app_zone [5m])`
	const labels = `detected_level="info", env="prod", job="web"`
	requireEngineSeries(t, []labelStateRow{row("a"), row("a"), row("b")}, [][2]string{
		{`max by (app_zone) (` + dropped + `)`, `{} "" 3`},
		{`topk by (app_zone) (1, ` + dropped + `)`, `{` + labels + `} "" 3`},
		{`max by (app_zone) (count_over_time({job="web"} | drop other [5m]))`, `{app_zone="a"} "" 2` + "\n" + `{app_zone="b"} "" 1`},
	})
}

// TestLevelStoredUnderADottedKey: a reader that names `detected_level` finds the
// one the stream stores as `detected.level`.
func TestLevelStoredUnderADottedKey(t *testing.T) {
	row := func(level, method string) labelStateRow {
		r := webRow(`x`, "info", map[string]string{"detected.level": level, "method": method})
		r.level = level
		return r
	}
	const rng = `count_over_time({job="web"}[5m])`
	requireEngineSeries(t, []labelStateRow{row("a", "get"), row("a", "get"), row("b", "put")}, [][2]string{
		{`max by (detected_level) (` + rng + `)`, `{detected_level="a"} "" 2` + "\n" + `{detected_level="b"} "" 1`},
		{`max by (detected_level, method) (` + rng + `)`, `{detected_level="a", method="get"} "" 2` + "\n" + `{detected_level="b", method="put"} "" 1`},
		{`topk by (detected_level) (1, ` + rng + ` > 0)`, `{detected_level="a", env="prod", job="web", method="get"} "" 2` + "\n" + `{detected_level="b", env="prod", job="web", method="put"} "" 1`},
	})
}

// TestReplacedLabelLeavesSeriesApart: two series keep their samples when a
// label_replace gives them one label set, also where a reader names the label.
func TestReplacedLabelLeavesSeriesApart(t *testing.T) {
	row := func(pod string) labelStateRow {
		return webRow(`x`, "info", map[string]string{"k8s.pod.name": pod})
	}
	const all = `label_replace(count_over_time({job="web"}[5m]), "k8s_pod_name", "all", "env", ".+")`
	const series = `{detected_level="info", env="prod", job="web", k8s_pod_name="all"} "" `
	requireEngineSeries(t, []labelStateRow{row("a"), row("a"), row("b")}, [][2]string{
		{all, series + "1\n" + series + "2"},
		{`topk by (k8s_pod_name) (5, ` + all + `)`, series + "1\n" + series + "2"},
		{all + ` unless on (k8s_pod_name) vector(1)`, series + "1\n" + series + "2"},
	})
}

// requireEngineSeries requires each query of cases to answer the series beside
// it over rows, and the reference engine too.
func requireEngineSeries(t *testing.T, rows []labelStateRow, cases [][2]string) {
	t.Helper()
	db := labelStateTable(t)
	insertLabelStateRows(t, db, rows)
	for _, c := range cases {
		query, want := c[0], strings.Split(c[1], "\n")
		if got, err := engineSeries(t, query, rows); err != nil || !slices.Equal(got, want) {
			t.Fatalf("%s: the reference answers %v\n%s", query, err, lineDifference(got, want))
		}
		if got := matrixSeries(t, db, 0, []string{query})[0]; !slices.Equal(got, want) {
			t.Errorf("%s\n%s", query, lineDifference(got, want))
		}
	}
}
