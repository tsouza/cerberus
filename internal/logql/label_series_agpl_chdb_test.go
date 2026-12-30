//go:build chdb_agpl_oracle

package logql

import (
	"maps"
	"slices"
	"testing"
)

// seriesCase is a metric query with the series the reference answers.
type seriesCase struct {
	query string
	// named is the label the query groups by that a record can hold in its
	// structured metadata, see [referenceSeriesOf].
	named string
	want  []string
}

// webRow is a record of one stream with line.
func webRow(line, level string, extra map[string]string) labelStateRow {
	r := labelStateRow{line: line, severity: level, level: level, resource: map[string]string{"job": "web", "env": "prod"}}
	maps.Copy(r.resource, extra)
	return r
}

// requireSeries requires want of the reference's extractor, and of ClickHouse at
// an instant and at both points of a range.
func requireSeries(t *testing.T, rows []labelStateRow, cases []seriesCase) {
	db := labelStateTable(t)
	insertLabelStateRows(t, db, rows)
	for _, c := range cases {
		t.Run(c.query, func(t *testing.T) {
			want := slices.Sorted(slices.Values(c.want))
			if got := referenceSeriesOf(t, c.query, c.named, rows); !slices.Equal(got, want) {
				t.Fatalf("the reference answers\n%s", lineDifference(got, want))
			}
			if got := matrixSeries(t, db, 0, []string{c.query})[0]; !slices.Equal(got, want) {
				t.Errorf("at an instant\n%s", lineDifference(got, want))
			}
			twice := slices.Sorted(slices.Values(slices.Concat(want, want)))
			if got := matrixSeries(t, db, matrixSeriesStep, []string{c.query})[0]; !slices.Equal(got, twice) {
				t.Errorf("over a range\n%s", lineDifference(got, twice))
			}
		})
	}
}

// TestRangeAggregationSeriesHoldPipelineLabels: a range aggregation that nothing
// groups has a series for each label set the pipeline leaves.
func TestRangeAggregationSeriesHoldPipelineLabels(t *testing.T) {
	requireSeries(t, []labelStateRow{
		webRow(`10.0.0.3 n=1`, "info", nil),
		webRow(`10.0.0.3 n=1`, "info", nil),
		webRow(`10.0.0.4 n=2`, "info", nil),
	}, []seriesCase{
		{query: "count_over_time({job=\"web\", env=\"prod\"} | pattern `<ip> <_>` [5m])", want: []string{
			`{detected_level="info", env="prod", ip="10.0.0.3", job="web"} "" 2`,
			`{detected_level="info", env="prod", ip="10.0.0.4", job="web"} "" 1`,
		}},
		{query: `count_over_time({job="web"} | logfmt [5m])`, want: []string{
			`{detected_level="info", env="prod", job="web", n="1"} "" 2`,
			`{detected_level="info", env="prod", job="web", n="2"} "" 1`,
		}},
		{query: "count_over_time({job=\"web\"} | regexp `n=(?P<n>[0-9])` | drop env, detected_level [5m])", want: []string{
			`{job="web", n="1"} "" 2`,
			`{job="web", n="2"} "" 1`,
		}},
		{query: `count_over_time({job="web"} | logfmt | label_format env="{{.n}}", n=missing [5m])`, want: []string{
			`{detected_level="info", env="1", job="web", n="1"} "" 2`,
			`{detected_level="info", env="2", job="web", n="2"} "" 1`,
		}},
		// Nothing after the stage names what it writes, but the series hold it.
		{query: `count_over_time({job="web"} | logfmt | label_format num=n [5m])`, want: []string{
			`{detected_level="info", env="prod", job="web", num="1"} "" 2`,
			`{detected_level="info", env="prod", job="web", num="2"} "" 1`,
		}},
		{query: `count_over_time({job="web"} | label_format where=env [5m])`, want: []string{`{detected_level="info", job="web", where="prod"} "" 3`}},
		{query: `count(count_over_time({job="web"} | logfmt | label_format num="{{.n}}" | keep num [5m]))`, want: []string{`{} "" 2`}},
		{query: `sum without (env) (count_over_time({job="web"} | logfmt [5m]))`, want: []string{
			`{detected_level="info", job="web", n="1"} "" 2`,
			`{detected_level="info", job="web", n="2"} "" 1`,
		}},
		{query: `count(count_over_time({job="web"} | logfmt [5m]))`, want: []string{`{} "" 2`}},
		{query: `max by (env) (count_over_time({job="web"} | logfmt [5m]))`, want: []string{`{env="prod"} "" 2`}},
		{query: `count(count_over_time({job="web"} | logfmt [5m]) > 1)`, want: []string{`{} "" 1`}},
	})

	line := webRow(`{"n":"1","_entry":"x"}`, "info", nil)
	requireSeries(t, []labelStateRow{line, line}, []seriesCase{
		{query: `count_over_time({job="web"} | json n [5m])`, want: []string{`{detected_level="info", env="prod", job="web", n="1"} "" 2`}},
		{query: `count_over_time({job="web"} | unpack [5m])`, want: []string{`{detected_level="info", env="prod", job="web", n="1"} "" 2`}},
	})
}

// TestRenameFromAbsentLabelKeepsTarget: a `label_format` rename from a label
// that is not there leaves the label it would have replaced.
func TestRenameFromAbsentLabelKeepsTarget(t *testing.T) {
	rows := []labelStateRow{
		webRow(`n=5`, "info", map[string]string{"pod": "a"}),
		webRow(`n=6`, "error", map[string]string{"pod": "b"}),
	}
	requireSeries(t, rows, []seriesCase{
		{query: `count_over_time({job="web"} | label_format pod=absent [5m])`, want: []string{
			`{detected_level="info", env="prod", job="web", pod="a"} "" 1`,
			`{detected_level="error", env="prod", job="web", pod="b"} "" 1`,
		}},
		{query: `count_over_time({job="web"} | label_format detected_level=absent [5m])`, want: []string{
			`{detected_level="info", env="prod", job="web", pod="a"} "" 1`,
			`{detected_level="error", env="prod", job="web", pod="b"} "" 1`,
		}},
		{query: `count_over_time({job="web"} | label_format detected_level=pod [5m])`, want: []string{
			`{detected_level="a", env="prod", job="web"} "" 1`,
			`{detected_level="b", env="prod", job="web"} "" 1`,
		}},
		{query: `sum by (detected_level) (count_over_time({job="web"} | label_format detected_level=absent [5m]))`, want: []string{
			`{detected_level="info"} "" 1`,
			`{detected_level="error"} "" 1`,
		}},
		{query: `sum by (pod) (count_over_time({job="web"} | label_format pod=absent [5m]))`, want: []string{`{pod="a"} "" 1`, `{pod="b"} "" 1`}},
		{query: `sum(count_over_time({job="web"} | label_format detected_level=absent | detected_level="error" [5m]))`, want: []string{`{} "" 1`}},
		{query: `sum by (n) (count_over_time({job="web"} | logfmt | label_format n=absent | n!="5" [5m]))`, want: []string{`{n="6"} "" 1`}},
	})
	db := labelStateTable(t)
	insertLabelStateRows(t, db, rows)
	for _, q := range []string{
		`{job="web"} | label_format detected_level=absent`,
		`{job="web"} | label_format detected_level=absent | detected_level="error"`,
		`{job="web"} | logfmt | label_format n=absent | n!="5"`,
		`{job="web"} | logfmt | label_format n=pod | n!="a"`,
	} {
		if got, want := labelStateAnswer(t, db, q), labelStateReference(t, q, rows); len(want) == 0 || !slices.Equal(got, want) {
			t.Errorf("%s\n%s", q, lineDifference(got, want))
		}
	}
}

// TestGroupingReadsLabelAsStagesLeftIt: `by` and `without` see a label that a
// stage wrote, renamed, kept, deleted, or deleted before another wrote it.
func TestGroupingReadsLabelAsStagesLeftIt(t *testing.T) {
	pod := func(level, pod string) labelStateRow {
		return webRow(`msg=x`, level, map[string]string{"k8s.pod.name": pod})
	}
	levels := func(name string) []string {
		return []string{`{` + name + `="info"} "" 2`, `{` + name + `="error"} "" 1`}
	}
	requireSeries(t, []labelStateRow{pod("info", "kp1"), pod("info", "kp2"), pod("error", "kp2")}, []seriesCase{
		{query: `sum by (detected_level) (count_over_time({job="web"} | label_format detected_level="{{.detected_level}}" [5m]))`, want: levels("detected_level")},
		{query: `sum by (level) (count_over_time({job="web"} | label_format level=detected_level [5m]))`, want: levels("level")},
		{query: `max by (level) (count_over_time({job="web"} | label_format level=detected_level | drop k8s_pod_name [5m]))`, want: levels("level")},
		{query: `sum without (level, k8s_pod_name) (count_over_time({job="web"} | label_format level=detected_level [5m]))`, want: []string{`{env="prod", job="web"} "" 3`}},
		{query: `sum without (detected_level, env, job) (count_over_time({job="web"} | keep k8s_pod_name=~".+", detected_level [5m]))`, want: []string{
			`{k8s_pod_name="kp1"} "" 1`, `{k8s_pod_name="kp2"} "" 2`,
		}},
		{query: `sum by (k8s_pod_name) (count_over_time({job="web"} | keep k8s_pod_name=~".+" [5m]))`, want: []string{
			`{k8s_pod_name="kp1"} "" 1`, `{k8s_pod_name="kp2"} "" 2`,
		}},
		{query: `sum by (detected_level) (count_over_time({job="web"} | label_format detected_level="debug" [5m]))`, want: []string{`{detected_level="debug"} "" 3`}},
		{query: `sum by (env) (count_over_time({job="web"} | drop env | label_format env=job [5m]))`, want: []string{`{} "" 3`}},
		{query: `sum by (detected_level) (count_over_time({job="web"} | drop detected_level="error" | label_format detected_level=job [5m]))`, want: []string{
			`{} "" 1`, `{detected_level="web"} "" 2`,
		}},
		{query: `sum by (env, k8s_pod_name) (count_over_time({job="web"} | drop k8s_pod_name="kp1" | label_format k8s_pod_name=job [5m]))`, want: []string{
			`{env="prod"} "" 1`, `{env="prod", k8s_pod_name="web"} "" 2`,
		}},
		{query: `sum by (msg) (count_over_time({job="web"} | logfmt | drop msg | logfmt [5m]))`, want: []string{`{} "" 3`}},
		{query: `sum by (env) (count_over_time({job="web"} | label_format was=env | label_format env=job [5m]))`, want: []string{`{} "" 3`}},
		{query: `sum by (k8s_pod_name) (count_over_time({job="web"} | drop k8s_pod_name="kp1" | drop k8s_pod_name="kp2" | label_format k8s_pod_name=job [5m]))`, want: []string{`{} "" 3`}},
		{query: `sum by (env) (count_over_time({job="web"} | drop env | label_format env=job [5m]) > 0)`, want: []string{`{env="web"} "" 3`}},
		{query: `max by (env) (count_over_time({job="web"} | drop env | label_format env=job [5m]))`, want: []string{`{env="web"} "" 1`}},
		{query: `sum by (k8s_pod_name) (count_over_time({job="web"} | keep k8s_pod_name="kp1" | label_format k8s_pod_name="x" [5m]))`, want: []string{
			`{k8s_pod_name="x"} "" 1`, `{} "" 2`,
		}},
		// A stage deletes no label that a record does not have.
		{query: `sum by (tenant) (count_over_time({job="web"} | keep tenant="a" | label_format tenant="x" [5m]))`, want: []string{`{tenant="x"} "" 3`}},
		{query: `sum by (tenant) (count_over_time({job="web"} | drop tenant | label_format tenant="x" [5m]))`, want: []string{`{tenant="x"} "" 3`}},
		// The label the format writes is the one stored under k8s.pod.name.
		{query: `count_over_time({job="web"} | drop detected_level | label_format k8s_pod_name=job [5m])`, want: []string{
			`{env="prod", k8s_pod_name="web"} "" 3`,
		}},
		{query: `count_over_time({job="web"} | drop detected_level | label_format k8s_pod_name=absent [5m])`, want: []string{
			`{env="prod", job="web", k8s_pod_name="kp1"} "" 1`, `{env="prod", job="web", k8s_pod_name="kp2"} "" 2`,
		}},
	})
}

// TestGroupingReadsAMatchedLabelAsStagesLeftIt: a label that the selector
// requires of every stream is grouped by as the stages left it, and not as the
// stream stores it.
func TestGroupingReadsAMatchedLabelAsStagesLeftIt(t *testing.T) {
	group := func(stages string, want ...string) seriesCase {
		return seriesCase{query: `sum by (env) (count_over_time({job="web", env="prod"} ` + stages + ` [5m]))`, want: want}
	}
	rows := []labelStateRow{
		webRow(`n=1`, "info", map[string]string{"pod": "a"}),
		webRow(`n=2`, "info", map[string]string{"pod": "b"}),
	}
	requireSeries(t, rows, []seriesCase{
		group(`| label_format env="q"`, `{env="q"} "" 2`),
		group(`| label_format env=pod`, `{env="a"} "" 1`, `{env="b"} "" 1`),
		group(`| label_format was=env`, `{} "" 2`),
		group(`| drop env`, `{} "" 2`),
		group(`| keep pod`, `{} "" 2`),
		group(`| label_format zone="q"`, `{env="prod"} "" 2`),
		group(`| logfmt`, `{env="prod"} "" 2`),
		// Nothing reads what the format writes, which leaves it out.
		group(`| logfmt | label_format m=n, k="{{.env}}" | pod!="a"`, `{env="prod"} "" 1`),
	})
}

// TestGroupingByLevelBesideDetectedLevel: `level` and `detected_level` are two
// labels once a stage wrote or deleted either.
func TestGroupingByLevelBesideDetectedLevel(t *testing.T) {
	leveled := func(level string) labelStateRow {
		r := webRow(`msg=x`, level, nil)
		r.metadata = map[string]string{"level": level}
		return r
	}
	requireSeries(t, []labelStateRow{leveled("info"), leveled("info"), leveled("error")}, []seriesCase{
		{query: `sum by (level, detected_level) (count_over_time({job="web"} [5m]))`, named: "level", want: []string{
			`{detected_level="info", level="info"} "" 2`, `{detected_level="error", level="error"} "" 1`,
		}},
		{query: `sum by (level, detected_level) (count_over_time({job="web"} | label_format detected_level="debug" [5m]))`, named: "level", want: []string{
			`{detected_level="debug", level="info"} "" 2`, `{detected_level="debug", level="error"} "" 1`,
		}},
		{query: `max by (level, detected_level) (count_over_time({job="web"} | label_format detected_level=job [5m]))`, named: "level", want: []string{
			`{detected_level="web", level="info"} "" 2`, `{detected_level="web", level="error"} "" 1`,
		}},
		{query: `sum by (level, detected_level) (count_over_time({job="web"} | label_format level="debug" [5m]))`, named: "level", want: []string{
			`{detected_level="info", level="debug"} "" 2`, `{detected_level="error", level="debug"} "" 1`,
		}},
		{query: `sum by (level) (count_over_time({job="web"} | label_format detected_level="debug" [5m]))`, named: "level", want: []string{
			`{level="info"} "" 2`, `{level="error"} "" 1`,
		}},
		{query: `sum by (level, detected_level) (count_over_time({job="web"} | drop detected_level="error" [5m]))`, named: "level", want: []string{
			`{detected_level="info", level="info"} "" 2`, `{level="error"} "" 1`,
		}},
		{query: `sum by (level, detected_level) (count_over_time({job="web"} | keep env [5m]))`, named: "level", want: []string{`{} "" 3`}},
		{query: `sum without (level) (count_over_time({job="web"} | label_format detected_level="debug" [5m]))`, want: []string{`{detected_level="debug", env="prod", job="web"} "" 3`}},
		{query: `sum(count_over_time({job="web"} | label_format detected_level="{{.level}}" [5m]))`, want: []string{`{} "" 3`}},
	})
}

// TestGroupingByLevelReadsTheDerivedLevel: `level` is the derived level of a
// record that has no label of that name, also after a stage on
// `detected_level`, on the rows the stage left it. The reference has no such
// alias.
func TestGroupingByLevelReadsTheDerivedLevel(t *testing.T) {
	db := labelStateTable(t)
	insertLabelStateRows(t, db, []labelStateRow{webRow(`msg=x`, "info", nil), webRow(`msg=x`, "error", nil)})
	for query, want := range map[string][]string{
		`sum by (level) (count_over_time({job="web"} [5m]))`: {`{level="error"} "" 1`, `{level="info"} "" 1`},
		`sum by (level, detected_level) (count_over_time({job="web"} | drop detected_level="error" [5m]))`: {
			`{detected_level="info", level="info"} "" 1`, `{} "" 1`,
		},
		`sum by (level) (count_over_time({job="web"} | label_format detected_level="debug" [5m]))`: {`{} "" 2`},
		// An outer aggregation reads no label an inner one left out.
		`max by (detected_level) (max_over_time({job="web"} | label_format n="2" | unwrap n [5m]) by (level))`: {`{} "" 2`},
	} {
		if got := matrixSeries(t, db, 0, []string{query})[0]; !slices.Equal(got, want) {
			t.Errorf("%s\n%s", query, lineDifference(got, want))
		}
	}
}

// TestGroupingReadsLabelWhereRecordHoldsIt: a label is what the stream has under
// its name, or else the structured metadata, or else a parser.
func TestGroupingReadsLabelWhereRecordHoldsIt(t *testing.T) {
	held := func(stream map[string]string, metadata string) labelStateRow {
		r := webRow(`tenant=parsed n=1`, "info", stream)
		if metadata != "" {
			r.metadata = map[string]string{"tenant": metadata}
		}
		return r
	}
	rows := []labelStateRow{
		held(map[string]string{"tenant": "stream"}, "metadata"),
		held(map[string]string{"tenant": ""}, "metadata"),
		held(nil, "metadata"),
		held(nil, ""),
	}
	requireSeries(t, rows, []seriesCase{
		{query: `sum by (tenant) (count_over_time({job="web"} [5m]))`, named: "tenant", want: []string{
			`{} "" 1`, `{tenant="metadata"} "" 2`, `{tenant="stream"} "" 1`,
		}},
		{query: `max by (tenant) (count_over_time({job="web"} [5m]))`, named: "tenant", want: []string{
			`{} "" 1`, `{tenant="metadata"} "" 2`, `{tenant="stream"} "" 1`,
		}},
		{query: `sum by (tenant) (count_over_time({job="web"} | logfmt [5m]))`, named: "tenant", want: []string{
			`{tenant="parsed"} "" 1`, `{tenant="metadata"} "" 2`, `{tenant="stream"} "" 1`,
		}},
		{query: `max_over_time({job="web"} | logfmt | unwrap n [5m]) by (tenant)`, named: "tenant", want: []string{
			`{tenant="parsed"} "" 1`, `{tenant="metadata"} "" 1`, `{tenant="stream"} "" 1`,
		}},
	})
}

// TestSeriesHoldLabelOnce: a label the stream stores under a dotted key and the
// structured metadata under its own is one label of the series.
func TestSeriesHoldLabelOnce(t *testing.T) {
	metadata := webRow(`n=1`, "info", nil)
	metadata.metadata = map[string]string{"k8s_pod_name": "kp1"}
	requireSeries(t, []labelStateRow{webRow(`n=1`, "info", map[string]string{"k8s.pod.name": "kp1"}), metadata}, []seriesCase{
		{query: `max by (k8s_pod_name) (count_over_time({job="web"} [5m]))`, named: "k8s_pod_name", want: []string{`{k8s_pod_name="kp1"} "" 2`}},
	})
}

// TestSeriesLevelIsTheStreams: a `detected_level` the stream has is the label,
// and not the level the record has beside it.
func TestSeriesLevelIsTheStreams(t *testing.T) {
	levels := []string{`{detected_level="info"} "" 2`, `{detected_level="warn"} "" 2`}
	requireSeries(t, []labelStateRow{
		webRow(`n=1`, "error", map[string]string{DetectedLevelLabel: "warn"}),
		webRow(`n=1`, "debug", map[string]string{DetectedLevelLabel: "warn"}),
		webRow(`n=1`, "info", nil),
		webRow(`n=1`, "info", map[string]string{DetectedLevelLabel: ""}),
	}, []seriesCase{
		{query: `count_over_time({job="web"} [5m])`, want: []string{
			`{detected_level="info", env="prod", job="web"} "" 2`, `{detected_level="warn", env="prod", job="web"} "" 2`,
		}},
		{query: `count_over_time({job="web"} | logfmt [5m])`, want: []string{
			`{detected_level="info", env="prod", job="web", n="1"} "" 2`, `{detected_level="warn", env="prod", job="web", n="1"} "" 2`,
		}},
		{query: `sum by (detected_level) (count_over_time({job="web"} [5m]))`, want: levels},
		{query: `sum by (detected_level) (count_over_time({job="web"} | logfmt [5m]))`, want: levels},
		{query: `max by (detected_level) (count_over_time({job="web"} [5m]))`, want: levels},
		{query: `max_over_time({job="web"} | logfmt | unwrap n [5m]) by (detected_level)`, want: []string{
			`{detected_level="info"} "" 1`, `{detected_level="warn"} "" 1`,
		}},
		{query: `sum by (detected_level, env) (count_over_time({job="web"} [5m]))`, want: []string{
			`{detected_level="info", env="prod"} "" 2`, `{detected_level="warn", env="prod"} "" 2`,
		}},
	})
}

// TestAggregationReadsLabelsOfAGroupedRange: what is around a range aggregation
// reads a label that the stream stores under a dotted key, also past the
// aggregation's own `without`.
func TestAggregationReadsLabelsOfAGroupedRange(t *testing.T) {
	pod := func(n, method, name string) labelStateRow {
		return webRow(`n=`+n+` method=`+method, "info", map[string]string{"service.name": "svc", "k8s.pod.name": name})
	}
	const rng = `max_over_time({job="web"} | logfmt | unwrap n | __error__="" [5m]) without (method)`
	requireSeries(t, []labelStateRow{pod("1", "get", "a"), pod("2", "put", "a"), pod("4", "get", "b")}, []seriesCase{
		{query: `max by (service_name) (` + rng + `)`, want: []string{`{service_name="svc"} "" 4`}},
		{query: `sum by (k8s_pod_name) (` + rng + `)`, want: []string{`{k8s_pod_name="a"} "" 2`, `{k8s_pod_name="b"} "" 4`}},
		{query: `max by (method) (` + rng + `)`, want: []string{`{} "" 4`}},
		// An unwrap takes the label it reads out of the series.
		{query: `max by (n) (` + rng + `)`, want: []string{`{} "" 4`}},
	})
}

// TestFilterBehindAnUncomputedStageReadsTheMetadata: where the structured
// metadata and the line hold one name, a filter reads the metadata's value, also
// behind a `| label_format` that the query does not compute.
func TestFilterBehindAnUncomputedStageReadsTheMetadata(t *testing.T) {
	row := func(line, status string) labelStateRow {
		r := webRow(line, "info", nil)
		if status != "" {
			r.metadata = map[string]string{"status": status}
		}
		return r
	}
	const counted = `sum(count_over_time({job="web"} | logfmt | label_format zz=path | status="200" [5m]))`
	requireSeries(t, []labelStateRow{
		// More records match in the metadata alone than in the line alone, so
		// that a filter that reads the line counts fewer.
		row("path=/a status=500", "200"),
		row("path=/a status=404", "200"),
		row("path=/b status=200", "500"),
		row("path=/c status=200", ""),
		row("path=/d status=200", "200"),
		row("path=/e", "200"),
		row("path=/f status=500", ""),
	}, []seriesCase{{query: counted, want: []string{`{} "" 5`}}})
}
