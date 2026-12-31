//go:build chdb_agpl_oracle

package logql

import (
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	_ "github.com/chdb-io/chdb-go/chdb/driver"

	"github.com/tsouza/cerberus/internal/api/format"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/logql"
)

// filteredRecord is one stored line: its stream's labels, its structured
// metadata and the line.
type filteredRecord struct {
	stream, metadata map[string]string
	line             string
}

// TestLabelFilterRegexpMatchesReference requires Loki's own lines of a label
// filter whose regular expression accepts the empty value, over records that
// have the label nowhere, in the stream, in the structured metadata and in the
// line, with several values. A stream selector, `| drop` and `| keep` read the
// same expression as it is written. No parser writes zone behind a filter on it:
// Loki drops a line as soon as a parser writes a value that a filter rejects
// (#5097).
func TestLabelFilterRegexpMatchesReference(t *testing.T) {
	var records []filteredRecord
	add := func(stream, metadata map[string]string, line string) {
		labels := map[string]string{"job": "a"}
		maps.Copy(labels, stream)
		records = append(records, filteredRecord{labels, metadata, fmt.Sprintf("%s i=%d", line, len(records))})
	}
	add(nil, nil, "x=0")
	add(nil, nil, "n=1")
	for _, zone := range []string{"eu", "us", "other", "1", "a", "EU"} {
		add(map[string]string{"zone": zone}, nil, "x=0")
		add(nil, map[string]string{"zone": zone}, "x=0")
		add(nil, nil, "x=0 zone="+zone)
	}
	for _, spelled := range []string{"eu", "other"} {
		add(map[string]string{"k8s.zone": spelled}, nil, "x=0")
		add(nil, map[string]string{"k8s.zone": spelled}, "x=0")
	}

	db, streams := filteredLogs(t, records)

	for _, expr := range []string{
		`eu|`, `eu|(us|)`, `(.*)|1`, `.+|`, `(?i)eu|`, `()`, // An alternative is left out.
		`a|1|`, `[0-9]+|`, `(eu)?`, `eu|us`, // Read as written.
	} {
		for _, op := range []string{`=~`, `!~`} {
			for _, query := range []string{
				`{job="a"} | zone%s`,
				`{job="a"} | k8s_zone%s`,
				`{job="a"} | absent%s`,
				`{job="a"} | logfmt | zone%s`,
				`{job="a"} | zone%s | logfmt n`,
				`{job="a"} | regexp "zone=(?P<zone>.+) i" | zone%s`,
				`{job="a"} | label_format x=zone | x%s`,
				`{job="a"} | drop zone | zone%s`,
				`{job="a"} | zone%s or job="b"`,
				`{job="a"} | logfmt | i>3 and zone%s`,
				`{job="a"} | logfmt | __error__%s`,
				`{job="a"} | detected_level%s`,
				`{job="a", zone%s}`,
				`{job="a"} | drop zone%s | zone=""`,
				`{job="a"} | keep job, zone%s | zone=""`,
			} {
				q := fmt.Sprintf(query, op+"`"+expr+"`")
				t.Run(q, func(t *testing.T) { requireReferenceLines(t, db, streams, q) })
			}
		}
	}
}

// TestLabelFilterRegexpKeepsAnyValueBesideALiteral requires Loki's own lines of
// a filter with a `.*` beside a literal that Loki looks for anywhere in the
// value: `neu` has the `eu` of `eu.*`.
func TestLabelFilterRegexpKeepsAnyValueBesideALiteral(t *testing.T) {
	job := map[string]string{"job": "a"}
	db, streams := filteredLogs(t, []filteredRecord{
		{job, nil, "absent"},
		{job, map[string]string{"region": "neu"}, "contains"},
		{job, map[string]string{"region": "eu"}, "equals"},
	})
	for _, expr := range []string{`eu.*|.*`, `eu|eu-1|.*`} {
		for op, want := range map[string][]string{`=~`: {"contains", "equals"}, `!~`: {"absent"}} {
			q := fmt.Sprintf("{job=\"a\"} | region%s`%s`", op, expr)
			if got := requireReferenceLines(t, db, streams, q); !slices.Equal(got, want) {
				t.Errorf("%s: the reference answers %q, want %q", q, got, want)
			}
		}
	}
}

// TestLabelFilterRegexpOverFixtureMatchesReference requires Loki's own lines of
// the query and the seed of label_filter_regex_literal_set_absent_label.txtar,
// whose seed the spec layer cannot show to Loki: it has structured metadata.
func TestLabelFilterRegexpOverFixtureMatchesReference(t *testing.T) {
	job := map[string]string{"job": "api"}
	db, streams := filteredLogs(t, []filteredRecord{
		{job, map[string]string{"region": "eu", "zone": "c", "host": "h.1"}, "eu-c-h.1"},
		{job, map[string]string{"host": "h2"}, "none-h2"},
		{job, map[string]string{"region": "us", "host": "h.1"}, "us-h.1"},
		{job, map[string]string{"region": "eu", "zone": "a", "host": "h.1"}, "eu-a-h.1"},
		{job, map[string]string{"region": "eu", "host": "hx1"}, "eu-hx1"},
		{job, map[string]string{"host": "H2"}, "none-H2"},
	})
	want := requireReferenceLines(t, db, streams, `{job="api"} | region=~"eu|" | zone!~"a|b" | host=~"h\\.1|(?i)H2"`)
	if !slices.Equal(want, []string{"eu-c-h.1"}) {
		t.Errorf("the fixture's expected rows are not the reference's lines %q", want)
	}
}

// filteredLogs is records as an otel_logs table and as the reference holds them.
func filteredLogs(t *testing.T, records []filteredRecord) (*sql.DB, []oracle.Stream) {
	t.Helper()
	var rows []string
	var streams []oracle.Stream
	for _, r := range records {
		rows = append(rows, logRow(seriesKeyStart, nil, "info", r.line, r.stream, r.metadata))
		metadata := map[string]string{DetectedLevelLabel: "info"}
		maps.Copy(metadata, format.NormalizeLabelMap(r.metadata))
		streams = append(streams, oracle.Stream{
			Labels:  format.NormalizeLabelMap(r.stream),
			Entries: []oracle.Entry{{TNanos: seriesKeyStart.UnixNano(), Line: r.line, Metadata: metadata}},
		})
	}
	return logsTable(t, rows), streams
}

// requireReferenceLines requires of ClickHouse the lines that the reference's
// engine answers the log query q with over streams, and returns those.
func requireReferenceLines(t *testing.T, db *sql.DB, streams []oracle.Stream, q string) []string {
	t.Helper()
	answer, err := oracle.EvaluateLogs(t, streams, oracle.LogQuery{Expr: q, Start: seriesKeyStart, End: seriesKeyStart.Add(time.Minute)})
	if err != nil {
		t.Fatalf("reference engine: %v", err)
	}
	var want []string
	for _, s := range answer {
		for _, e := range s.Entries {
			want = append(want, e.Line)
		}
	}
	slices.Sort(want)
	if got := onlyLines(t, db, q); !slices.Equal(got, want) {
		t.Errorf("lines differ from the reference\n got  %q\n want %q", got, want)
	}
	return want
}

// onlyLines is each line that ClickHouse answers the log query q with, in order.
func onlyLines(t *testing.T, db *sql.DB, q string) []string {
	t.Helper()
	rows, err := db.Query("SELECT `" + LogLineColumn + "` FROM (" + labelStateStatement(t, q) + ")")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	slices.Sort(out)
	return out
}
