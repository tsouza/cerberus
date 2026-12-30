//go:build chdb_agpl_oracle

package logql

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	lokisyntax "github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/api/format"
)

// seriesForm is a metric query over a log selector, written with %[1]s for the
// selector and %[2]s for the name of the matrix's label.
type seriesForm struct {
	text string
	// named is set for a form that groups by the matrix's label, wherever the
	// record holds it.
	named bool
}

// seriesForms are the metric queries the matrix runs over each chain of stages:
// a range aggregation on its own, grouped by itself, and under aggregations that
// merge its series, need them apart, and answer them.
var seriesForms = []seriesForm{
	{text: `count_over_time(%[1]s [5m])`},
	{text: `sum_over_time(%[1]s | unwrap n [5m])`},
	{text: `max_over_time(%[1]s | unwrap n [5m]) without (%[2]s)`},
	{text: `max_over_time(%[1]s | unwrap n [5m]) by (%[2]s, ` + matrixCopy + `)`, named: true},
	{text: `sum by (%[2]s, ` + matrixCopy + `) (count_over_time(%[1]s [5m]))`, named: true},
	{text: `sum by (%[2]s, ` + matrixCopy + `) (sum_over_time(%[1]s | unwrap n [5m]))`, named: true},
	{text: `sum without (%[2]s) (count_over_time(%[1]s [5m]))`},
	{text: `sum(count_over_time(%[1]s [5m]))`},
	{text: `count(count_over_time(%[1]s [5m]))`},
	{text: `max by (%[2]s, ` + matrixCopy + `) (count_over_time(%[1]s [5m]))`, named: true},
	{text: `max without (` + matrixCopy + `) (count_over_time(%[1]s [5m]))`},
	{text: `count(count_over_time(%[1]s [5m]) > 1)`},
}

// All pairs of stages under all forms take the lane too long: it runs one pair
// in matrixSeriesPairStep, which shares no factor with the number of stages.
const matrixSeriesPairStep = 97

// matrixSeriesRangeStep is how many forms there are to one that runs over a range
// too, another for each chain.
const matrixSeriesRangeStep = 4

// matrixSeriesStep is the step of the range queries. Every record is in the
// window of both of their points, which answer what the instant query does.
const matrixSeriesStep = 15 * time.Second

// TestSeriesAfterStagesMatrixMatchesReference compares, for every place a
// record can hold a label in, the series a metric query answers after stages
// that read and write the label with those of the reference's own extractor.
func TestSeriesAfterStagesMatrixMatchesReference(t *testing.T) {
	db := labelStateTable(t)
	for _, l := range matrixLabels {
		chains, pairs := l.chains()
		for i := matrixPairFirst; i < len(pairs); i += matrixSeriesPairStep {
			chains = append(chains, pairs[i])
		}
		compareSeries(t, db, l, chains)
	}
}

// settledSeries is [matrixLabel.settled] for the series after chain, which also
// depend on
//   - a stream label that is empty (#5023), and a `detected_level` of the stream
//     beside the derived one (#4918);
//   - the name a parser gives a label the record holds (#4918);
//   - the error `| json` marks a line that is not JSON with (#4971);
//   - a label stored under another key than the others store it, or a parser
//     writes it, under (#5067).
func (l matrixLabel) settledSeries(chain string, r matrixRow) bool {
	held := func(value string) bool { return value != matrixAbsent && value != "" }
	parses := strings.Contains(chain, "logfmt") || strings.Contains(chain, "json") || strings.Contains(chain, "regexp")
	switch {
	case l.name != l.keys[0].stream && (!r.dotted || parses && r.field != matrixAbsent),
		r.stream == "", l.name == DetectedLevelLabel && held(r.stream),
		parses && r.field != matrixAbsent && (held(r.stream) || held(r.metadata) || l.name == DetectedLevelLabel),
		strings.Contains(chain, "json") && !strings.HasPrefix(r.line, "{"):
		return false
	}
	return l.settled(chain, r)
}

// compareSeries compares every form over chains, over the records whose labels
// no other open defect concerns.
func compareSeries(t *testing.T, db *sql.DB, l matrixLabel, chains []string) {
	t.Helper()
	all := l.rows()
	// The chains that compare the same records run over one table of them.
	kept := map[string][]string{}
	for _, chain := range chains {
		var ids strings.Builder
		for _, r := range all {
			if l.settledSeries(chain, r) {
				fmt.Fprintf(&ids, "%s,", r.labelStateRow.metadata[matrixRecord])
			}
		}
		if ids.Len() > 0 {
			kept[ids.String()] = append(kept[ids.String()], chain)
		}
	}
	for ids, chains := range kept {
		rows := stored(slices.DeleteFunc(slices.Clone(all), func(r matrixRow) bool {
			return !slices.Contains(strings.Split(ids, ","), r.labelStateRow.metadata[matrixRecord])
		}))
		if _, err := db.Exec("TRUNCATE TABLE otel_logs"); err != nil {
			t.Fatalf("truncate: %v", err)
		}
		insertLabelStateRows(t, db, rows)
		for turn, chain := range chains {
			var queries, ranged []string
			for i, form := range seriesForms {
				queries = append(queries, fmt.Sprintf(form.text, strings.TrimSpace(`{job="`+l.name+`"} `+chain), l.name))
				if (i+turn)%matrixSeriesRangeStep == 0 {
					ranged = append(ranged, queries[i])
				}
			}
			got, points := matrixSeries(t, db, 0, queries), matrixSeries(t, db, matrixSeriesStep, ranged)
			for i, q := range queries {
				named := ""
				if seriesForms[i].named {
					named = l.name
				}
				want := referenceSeriesOf(t, q, named, rows)
				if !slices.Equal(got[i], want) {
					t.Errorf("%s\n%s", q, lineDifference(got[i], want))
				}
				twice := slices.Sorted(slices.Values(slices.Concat(want, want)))
				if at := slices.Index(ranged, q); at >= 0 && !slices.Equal(points[at], twice) {
					t.Errorf("%s over a range\n%s", q, lineDifference(points[at], twice))
				}
			}
		}
	}
}

// matrixSeries is the sorted series ClickHouse answers each of queries with, at
// the end of the window or, given a step, at two points a step apart.
func matrixSeries(t *testing.T, db *sql.DB, step time.Duration, queries []string) [][]string {
	t.Helper()
	var statements []string
	for i, q := range queries {
		statements = append(statements, fmt.Sprintf("SELECT %d, toJSONString(`%s`), toString(`%s`) FROM (%s)", i, sampleAttributesCol, sampleValueCol, labelStateStatementAt(t, q, step)))
	}
	rows, err := db.Query(strings.Join(statements, " UNION ALL "))
	if err != nil {
		t.Fatalf("query: %v\n%v", err, queries)
	}
	defer func() { _ = rows.Close() }()
	out := make([][]string, len(queries))
	for rows.Next() {
		var i int
		var attrs, value string
		if err := rows.Scan(&i, &attrs, &value); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out[i] = append(out[i], answerText("", value, seriesLabels(t, attrs)))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	for _, series := range out {
		slices.Sort(series)
	}
	return out
}

// seriesLabels is the labels of a series as the HTTP response names them, which
// leaves out the empty ones.
func seriesLabels(t *testing.T, attrs string) map[string]string {
	t.Helper()
	lbls := map[string]string{}
	if err := json.Unmarshal([]byte(attrs), &lbls); err != nil {
		t.Fatalf("labels %q: %v", attrs, err)
	}
	maps.DeleteFunc(lbls, func(_, v string) bool { return v == "" })
	return format.NormalizeLabelMap(lbls)
}

// referenceSeriesOf is the sorted series the reference answers q with over
// rows. Cerberus makes no series of the structured metadata a record holds,
// apart from the level and a label the query groups by, which is named: the
// others are left out of the reference's samples.
func referenceSeriesOf(t *testing.T, q, named string, rows []labelStateRow) []string {
	t.Helper()
	expr, err := lokisyntax.ParseExpr(q)
	if err != nil {
		t.Fatalf("reference parse %s: %v", q, err)
	}
	sample := expr.(lokisyntax.SampleExpr)
	extractors, err := sample.Extractors()
	if err != nil || len(extractors) != 1 {
		t.Fatalf("reference extractors: %v, %v", extractors, err)
	}
	selector, err := sample.Selector()
	if err != nil {
		t.Fatalf("reference selector: %v", err)
	}
	values := map[string]*referenceSeries{}
	for _, r := range rows {
		samples, ok := extractors[0].ForStream(r.stream()).ProcessString(referenceTime, r.line, r.structured())
		if !ok {
			continue
		}
		// A pipeline answers a label set as it first did, metadata or not, so
		// each record has its own.
		pipeline, err := selector.Pipeline()
		if err != nil {
			t.Fatalf("reference pipeline: %v", err)
		}
		var metadata []string
		if _, lbls, ok := pipeline.ForStream(r.stream()).ProcessString(referenceTime, r.line, r.structured()); ok {
			lbls.StructuredMetadata().Range(func(l labels.Label) {
				if l.Name != DetectedLevelLabel && l.Name != named {
					metadata = append(metadata, l.Name)
				}
			})
		}
		for _, s := range samples {
			// A labels.Builder would leave out the labels with an empty value.
			kept := labels.NewScratchBuilder(s.Labels.Labels().Len())
			s.Labels.Labels().Range(func(l labels.Label) {
				if !slices.Contains(metadata, l.Name) {
					kept.Add(l.Name, l.Value)
				}
			})
			lbls := kept.Labels()
			key := lbls.String()
			if values[key] == nil {
				values[key] = &referenceSeries{labels: lbls}
			}
			values[key].values = append(values[key].values, s.Value)
		}
	}
	var out []string
	for _, s := range referenceAggregation(t, sample, slices.Collect(maps.Values(values))) {
		lbls := s.labels.Map()
		maps.DeleteFunc(lbls, func(_, v string) bool { return v == "" })
		out = append(out, answerText("", fmt.Sprint(s.values[0]), lbls))
	}
	slices.Sort(out)
	return out
}
