//go:build chdb_agpl_oracle

package logql

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	lokisyntax "github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/prometheus/prometheus/model/labels"

	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/logql"
)

// groupedLabelStream is one stored stream and its lines.
type groupedLabelStream struct {
	service string
	stored  map[string]string
	lines   []string
}

// groupedLabelStreams are the streams of each kind of row, by the value of
// their job label. Every kind holds each label the queries group by with
// several values, stored under its own name, under a dotted one, under both
// with different values, as the empty string, and on some streams not at all.
var groupedLabelStreams = map[string][]groupedLabelStream{
	"clean": {
		{"alpha", map[string]string{"pod": "p1", "k8s.pod.name": "k1", "app.id": "dotted", "app_id": "plain", "zone": ""}, []string{"n=1 msg=m0 d=5s", "n=7 msg=m1 d=1s", "n=9 msg=m0 d=5s"}},
		{"beta", map[string]string{"pod": "p1", "k8s.pod.name": "k2", "app.id": "dotted", "zone": "z"}, []string{"n=12 msg=m2 d=4s", "n=21 msg=m1 d=2s"}},
		{"gamma", map[string]string{"pod": "p2", "app_id": "plain"}, []string{"n=20 msg=m0 d=3s", "n=13 msg=m0 d=9s", "n=22 msg=m1 d=9s"}},
	},
	"oops": {
		{"alpha", map[string]string{"pod": "p1", "k8s.pod.name": "k3", "app.id": "dotted", "app_id": "plain", "zone": ""}, []string{"n=oops msg=m0 d=5s", "n=40 msg=m1 d=1s"}},
		{"beta", map[string]string{"pod": "p3", "k8s.pod.name": "k1", "zone": "z"}, []string{"n=x msg=m2 d=4s", "n=oops msg=m1 d=2s"}},
	},
	// Each line names the label it sets twice, by its source and by its name.
	"twice": {
		{"alpha", map[string]string{"pod": "p1"}, []string{"n=1 msg=m0 pod=own x=own", "n=2 pod=own x=own msg=m1"}},
	},
	"mixed": {
		{"alpha", map[string]string{"pod": "p1", "k8s.pod.name": "k1", "zone": ""}, []string{`{"n":"3","msg":"m0","_entry":"e"}`, `{"n":"oops","msg":"m1","_entry":"e"}`, "n=5 msg=m0"}},
		{"beta", map[string]string{"pod": "p2", "app.id": "dotted", "zone": "z"}, []string{`{"n":"8","msg":"m0","_entry":"e"}`, "n=30 msg=m2"}},
	},
}

// groupedLabelRows are the kinds of row a query reads: rows whose value
// converts, rows whose value does not, and rows one of the parsers fails on.
var groupedLabelRows = []string{
	`{service_name=~".+", job="clean"} | logfmt | unwrap n`,
	`{service_name=~".+", job="oops"} | logfmt | unwrap n`,
	`{service_name=~".+", job="mixed"} | logfmt | unpack | unwrap n`,
}

// groupedLabelQueries are aggregations by each of the labels, over series an
// inner grouping keeps apart by none, by some, or by all but some labels.
func groupedLabelQueries() []string {
	var queries []string
	for _, rows := range groupedLabelRows {
		for _, label := range []string{`pod`, `k8s_pod_name`, `app_id`, `zone`, `absent`, `service_name`} {
			for _, inner := range []string{``, ` by (` + label + `, msg)`, ` by (msg)`, ` without (msg, d)`, ` without (` + label + `)`} {
				for _, op := range []string{`max`, `avg`, `count`, `stddev`, `sum`} {
					queries = append(queries, op+` by (`+label+`) (max_over_time(`+rows+` [5m])`+inner+`)`)
				}
				queries = append(queries, `topk(1, avg_over_time(`+rows+` [5m])`+inner+`)`)
			}
		}
	}
	return queries
}

// parserHintQueries read labels that parsers extract, delete and name again.
// Which of them the reference extracts follows from what the stages before did
// and from what the query groups by ([requiredLabels], [labelsBefore]).
// No typed `| logfmt` here names one key for two labels: the reference sets
// either of them, by the order of a Go map.
var parserHintQueries = []string{
	// A deleted label is not extracted again.
	`sum(stddev_over_time({job="clean"} | logfmt | drop msg, d | logfmt | unwrap n [5m]))`,
	`stddev_over_time({job="clean"} | label_format msg="" | logfmt | unwrap duration(d) [5m]) by (msg)`,
	`max without (service_name) (max_over_time({service_name=~".+", job="clean"} | logfmt | drop service_name | logfmt service_name="msg" | unwrap n [5m]))`,
	`max_over_time({job="clean"} | logfmt | drop msg | pattern "<_> msg=<msg> <_>" | unwrap n [5m])`,
	`max_over_time({job="clean"} | logfmt | drop msg | regexp "msg=(?P<msg>m.)" | unwrap n [5m])`,
	`max_over_time({job="clean"} | logfmt | drop msg="m0" | logfmt | unwrap n [5m])`,
	`max_over_time({job="clean"} | logfmt | keep d, n | logfmt | unwrap n [5m])`,
	`max_over_time({job="clean"} | logfmt | label_format was=msg | logfmt | unwrap n [5m])`,
	// One a typed parser names is.
	`max_over_time({job="clean"} | logfmt | drop msg, d | logfmt msg | unwrap n [5m])`,
	`max_over_time({job="clean"} | logfmt | logfmt msg="d", d="msg" | unwrap n [5m])`,
	// An extracted one is not extracted again under another name.
	`max_over_time({job="clean"} | logfmt | logfmt x="msg" | unwrap n [5m])`,
	`max_over_time({job="clean"} | logfmt n, x="msg", msg="d" | unwrap n [5m])`,
	// The first pair stands for a label moved away from a stream label.
	`max_over_time({job="clean"} | logfmt n, pod="msg" | unwrap n [5m])`,
	`max_over_time({job="twice"} | logfmt pod="msg", n | unwrap n [5m])`,
	`max_over_time({job="twice"} | logfmt x="msg", n | unwrap n [5m])`,

	// Only the labels the query needs are extracted, and only until all are.
	`first_over_time({job="clean"} | logfmt x="msg" | logfmt | unwrap n [5m]) by (x)`,
	`max_over_time({job="clean"} | logfmt n, x="msg" | unwrap n [5m]) by (x)`,
	`max_over_time({job="clean"} | logfmt n, x="msg" | unwrap n [5m]) by (x, msg)`,
	`max_over_time({job="clean"} | logfmt n, msg | unwrap n [5m]) by (msg)`,
	`max_over_time({job="clean"} | logfmt n, msg | unwrap n [5m]) by (msg, pod)`,
	`max_over_time({job="clean"} | logfmt n, msg | unwrap n [5m]) without (msg)`,
	`max by (msg) (max_over_time({job="clean"} | logfmt n, msg | unwrap n [5m]))`,
	`sum by (n, msg) (count_over_time({job="clean"} | logfmt n, msg [5m]))`,
	`sum by (msg, d) (count_over_time({job="clean"} | logfmt msg, d [5m]))`,
	`sum by (x) (count_over_time({job="clean"} | logfmt x="msg" [5m]))`,
	`sum by (x) (count_over_time({job="clean"} | logfmt x="msg" | msg="" [5m]))`,
	`sum by (y) (count_over_time({job="clean"} | logfmt x="msg" | label_format y="{{ if .x }}{{ .msg }}{{ end }}" [5m]))`,
	`sum by (y) (count_over_time({job="clean"} | logfmt x="msg" | line_format "{{ .d }}" | label_format y=x [5m]))`,
	`sum by (pod) (rate({job="clean"} | logfmt pod, n | n > 1 [5m]))`,
	`sum by (pod_extracted) (count_over_time({job="clean"} | logfmt pod="msg" [5m]))`,
	`sum by (msg) (count_over_time({job="clean"} | logfmt msg | logfmt | json [5m]))`,
	`sum by (msg) (bytes_over_time({job="mixed"} | logfmt | unpack [5m]))`,
	`sum by (msg) (bytes_over_time({job="mixed"} | unpack | logfmt [5m]))`,
	`sum by (x) (count_over_time({job="clean"} | logfmt msg, x="d" | json msg="n" [5m]))`,
	`max_over_time({job="clean"} | logfmt | unwrap n | msg="m0" [5m]) by (d)`,
}

// TestGroupedLabelMatchesReference requires the reference's answer of every
// aggregation by a label, whatever produced the series it reads the label of,
// and of every query on which its parsers leave a label out.
func TestGroupedLabelMatchesReference(t *testing.T) {
	at := oracle.Query{Start: seriesKeyInstant.Start, End: seriesKeyInstant.End}
	var rows []string
	for _, job := range slices.Sorted(maps.Keys(groupedLabelStreams)) {
		for _, s := range groupedLabelStreams[job] {
			resource := maps.Clone(s.stored)
			resource["job"] = job
			for _, line := range s.lines {
				rows = append(rows, logRow(seriesKeyStart.Add(time.Duration(len(rows))*time.Second), map[string]string{"service_name": s.service}, "info", line, resource, nil))
			}
		}
	}
	db := logsTable(t, rows)
	for _, query := range append(groupedLabelQueries(), parserHintQueries...) {
		t.Run(query, func(t *testing.T) {
			expr, err := lokisyntax.ParseExpr(query)
			if err != nil {
				t.Fatalf("reference parser: %v", err)
			}
			want := extractorAnswer(t, expr.(lokisyntax.SampleExpr))
			if len(want) == 0 {
				t.Fatal("the reference answers nothing, so the query compares nothing")
			}
			at.Expr = query
			got := seriesKeyAnswer(t, db, at)
			for i := range got {
				got[i].TMillis = 0
			}
			slices.SortFunc(got, compareSeries)
			slices.SortFunc(want, compareSeries)
			if !slices.EqualFunc(got, want, sameSample) {
				t.Errorf("answers differ from the reference\n got  %v\n want %v", got, want)
			}
		})
	}
}

// extractorAnswer is what the reference answers e, a range aggregation or a
// vector aggregation of one, over [groupedLabelStreams]: its extractors make
// the samples, and the aggregations are done here. The reference's own engine
// answers a query with an error sample by that error.
func extractorAnswer(t *testing.T, e lokisyntax.SampleExpr) []oracle.Result {
	t.Helper()
	outer, _ := e.(*lokisyntax.VectorAggregationExpr)
	inner, _ := e.(*lokisyntax.RangeAggregationExpr)
	if outer != nil {
		inner = outer.Left.(*lokisyntax.RangeAggregationExpr)
	}
	series := aggregated(strings.TrimSuffix(inner.Operation, "_over_time"), extractedSamples(t, e))
	if outer == nil {
		return series
	}
	if outer.Operation == lokisyntax.OpTypeTopK {
		slices.SortFunc(series, func(a, b oracle.Result) int { return cmp.Compare(b.Value, a.Value) })
		return series[:outer.Params]
	}
	for i := range series {
		maps.DeleteFunc(series[i].Labels, func(name, _ string) bool {
			return slices.Contains(outer.Grouping.Groups, name) == outer.Grouping.Without
		})
	}
	return aggregated(outer.Operation, series)
}

// extractedSamples are the samples the reference extracts for e.
func extractedSamples(t *testing.T, e lokisyntax.SampleExpr) []oracle.Result {
	t.Helper()
	extractors, err := e.Extractors()
	if err != nil {
		t.Fatalf("reference extractors: %v", err)
	}
	groups, err := e.MatcherGroups()
	if err != nil {
		t.Fatalf("reference matchers: %v", err)
	}
	var out []oracle.Result
	for _, job := range slices.Sorted(maps.Keys(groupedLabelStreams)) {
		for _, s := range groupedLabelStreams[job] {
			stream := map[string]string{"job": job, DetectedLevelLabel: "info"}
			for _, name := range slices.Sorted(maps.Keys(s.stored)) {
				// Of two spellings the one that is the label's name counts.
				label := strings.ReplaceAll(name, ".", "_")
				if own, ok := s.stored[label]; ok && own != "" {
					stream[label] = own
				} else {
					stream[label] = s.stored[name]
				}
			}
			matched := true
			for _, m := range groups[0].Matchers {
				if m.Name == "service_name" {
					stream[m.Name] = s.service
				}
				matched = matched && m.Matches(stream[m.Name])
			}
			if !matched {
				continue
			}
			extractor := extractors[0].ForStream(labels.FromMap(stream))
			for _, line := range s.lines {
				samples, _ := extractor.ProcessString(0, line, labels.EmptyLabels())
				for _, sample := range samples {
					out = append(out, oracle.Result{Labels: sample.Labels.Labels().Map(), Value: sample.Value})
				}
			}
		}
	}
	return out
}

// aggregated is op of the values of each series, in their order.
func aggregated(op string, samples []oracle.Result) []oracle.Result {
	values := map[string][]float64{}
	series := map[string]map[string]string{}
	for _, s := range samples {
		maps.DeleteFunc(s.Labels, func(_, v string) bool { return v == "" })
		key := fmt.Sprint(s.Labels)
		values[key], series[key] = append(values[key], s.Value), s.Labels
	}
	var out []oracle.Result
	for key, v := range values {
		var sum, squares float64
		for _, x := range v {
			sum += x
		}
		mean := sum / float64(len(v))
		for _, x := range v {
			squares += (x - mean) * (x - mean)
		}
		out = append(out, oracle.Result{Labels: series[key], Value: map[string]float64{
			"sum":    sum,
			"rate":   sum / (5 * time.Minute).Seconds(),
			"count":  float64(len(v)),
			"avg":    mean,
			"max":    slices.Max(v),
			"first":  v[0],
			"bytes":  sum,
			"stddev": math.Sqrt(squares / float64(len(v))),
		}[op]})
	}
	return out
}
