//go:build chdb_agpl_oracle

// Differential coverage for [compileTemplate] against the reference
// engine's own `| line_format` stage.
//
// Each template in the corpus is rendered twice for every row: by the
// reference — Loki's pipeline, built from the parsed query and run
// in-process — and by ClickHouse, evaluating the expression
// compileTemplate lowers the template to. The two must agree byte for
// byte. The refused corpus checks the other half of the contract: a
// construct the lowering cannot reproduce is rejected with a
// [TemplateError], never rendered approximately.

package logql

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	_ "github.com/chdb-io/chdb-go/chdb/driver"
	lokisyntax "github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// templateOracleRow is one row both engines render a template for.
type templateOracleRow struct {
	labels map[string]string
	line   string
	ts     int64
}

var templateOracleRows = []templateOracleRow{
	{
		labels: map[string]string{
			"app": "api", "level": "error", "path": "/a/b/c", "num": "42", "empty": "",
			"spaces": " \t pad me  \n", "unicode": "Ünïcödé ΣΑΣ straße", "nl": "x\ny", "invalid": "a\xffb\xc3",
		},
		line: "hello world",
		ts:   time.Date(2024, 1, 15, 14, 5, 9, 123_450_000, time.UTC).UnixNano(),
	},
	{
		labels: map[string]string{"app": "web-frontend", "level": "info", "path": "relative", "num": "-7"},
		line:   "\x1b[31mred\x1b[0m line\nsecond",
		ts:     time.Date(2023, 12, 3, 0, 0, 0, 0, time.UTC).UnixNano(),
	},
	{
		labels: map[string]string{"app": "x", "level": "warn"},
		line:   "",
		ts:     time.Date(2025, 7, 4, 23, 59, 59, 999_999_999, time.UTC).UnixNano(),
	},
	{
		labels: map[string]string{"app": "ab", "path": "//", "unicode": "日本語テキスト"},
		line:   "a/b a/b",
		ts:     time.Date(2022, 2, 28, 12, 30, 1, 7_000, time.UTC).UnixNano(),
	},
}

// templateOracleSupported are templates the lowering renders. Each is
// written as the reference parses it inside a backtick-quoted LogQL
// string.
var templateOracleSupported = []string{
	`{{.app}}`,
	`{{ .missing }}`,
	`prefix {{.app}} - {{ .level }} suffix`,
	`{{ __line__ }}`,
	`{{ __line__ | ToUpper }}`,
	`{{ ToLower .unicode }}`,
	`{{ upper .unicode }}`,
	`{{ lower .app }}`,
	`[{{ .spaces | TrimSpace }}]`,
	`[{{ trim .spaces }}]`,
	`{{ Replace .path "/" "_" -1 }}`,
	`{{ Replace .path "/" "_" 1 }}`,
	`{{ Replace .path "/" "_" 0 }}`,
	`{{ replace "a" "o" .app }}`,
	`{{ Trim .path "/" }}`,
	`{{ TrimLeft .path "/a" }}`,
	`{{ TrimRight .path "/c" }}`,
	`{{ trimAll "/" .path }}`,
	`{{ TrimPrefix .path "/a" }}`,
	`{{ TrimSuffix .path "/c" }}`,
	`{{ trimPrefix "/a" .path }}`,
	`{{ trimSuffix "c" .path }}`,
	`{{ if contains "a" .path }}yes{{ else }}no{{ end }}`,
	`{{ contains "" .missing }}`,
	`{{ hasPrefix "/a" .path }} {{ hasSuffix "c" .path }}`,
	`{{ b64enc .app }}`,
	`{{ b64enc .unicode }}`,
	`{{ indent 2 __line__ }}`,
	`{{ nindent 2 __line__ }}`,
	`{{ repeat 3 .app }}`,
	`{{ trunc 3 .app }}`,
	`{{ trunc -3 .app }}`,
	`{{ trunc 0 .app }}`,
	`[{{ alignLeft 5 .app }}]`,
	`[{{ alignRight 5 .unicode }}]`,
	`[{{ alignRight 0 .app }}]`,
	`[{{ alignLeft 0 .app }}]`,
	`[{{ alignLeft -1 .app }}]`,
	`{{ default "none" .missing }}`,
	`{{ .level | default "none" }}`,
	`{{ regexReplaceAll "(\\w+)/(\\w+)" .path "${2}-$1" }}`,
	`{{ regexReplaceAll "[aeiou]" .app "$$x$1y\\z" }}`,
	`{{ regexReplaceAll "(?P<first>\\w)" .app "<$first>" }}`,
	`{{ regexReplaceAllLiteral "[aeiou]" .app "$1\\" }}`,
	`{{ count "a" .path }} {{ count "/" .path }}`,
	`{{ len .app }} {{ len .unicode }}`,
	`{{ if eq .level "error" "warn" }}bad{{ else if eq .level "info" }}ok{{ else }}other{{ end }}`,
	`{{ if and .app .level }}both{{ end }}`,
	`{{ or .missing .app }}`,
	`{{ and .app .missing "z" }}`,
	`{{ not .missing }}`,
	`{{ if lt .app "m" }}lo{{ else }}hi{{ end }} {{ ge .app "ab" }} {{ ne .app "x" }}`,
	`{{ printf "%s=%s %d %v%%" .app .level (len .app) (eq .app "x") }}`,
	`{{ print .app 1 2 .level true }}`,
	`{{ println .app .level }}`,
	`{{ $x := .app }}{{ $x }}-{{ $x }}`,
	`{{ with .level }}L={{ . }}{{ else }}none{{ end }}`,
	`{{ with $v := .missing }}x{{ else }}none{{ end }}`,
	`{{ __timestamp__ }}`,
	`{{ __timestamp__ | unixEpoch }} {{ __timestamp__ | unixEpochMillis }} {{ __timestamp__ | unixEpochNanos }}`,
	`{{ __timestamp__ | date "2006-01-02T15:04:05.000Z07:00" }}`,
	`{{ date "Mon Jan _2 3:4:5 PM 2006 .999 -0700 MST" __timestamp__ }}`,
	`{{ date "January Monday 06 002 __2 pm 15 01 02 03 04 05 1 2 ,000000" __timestamp__ }}`,
	`{{ date "Janet Monaco _2006 -07:00 Z0700" __timestamp__ }}`,
	`{{ add (len .app) 3 }} {{ add }} {{ sub 10 (len .app) }} {{ mul 2 3 4 }}`,
	`{{ div (len .path) 2 }} {{ mod (len .path) 3 }} {{ div -7 2 }} {{ mod -7 3 }}`,
	`{{ max 1 (len .app) 3 }} {{ min 4 (len .app) }}`,
	`{{- .app -}}  `,
	`{{/* comment */}}x`,
	`{{ .app | printf "%v" }}`,
	`{{ eq (len .app) 3 }}`,
	`{{ if .empty }}y{{ else }}n{{ end }}`,
	`{{ ToUpper (ToLower .unicode) }}`,
	`{{ .nl }}`,
	`{{ regexReplaceAll "x.y" .nl "Z" }} {{ count "." .nl }}`,
	`{{ upper .invalid }}|{{ alignLeft 2 .invalid }}|{{ alignRight 9 .invalid }}|{{ len .invalid }}`,
	`{{ lower "ΣΑΣ İ ß ᾳ" }} {{ upper "ΣΑΣ İ ß ᾳ ﬁ ǅ" }}`,
}

// templateOracleRefused are templates the lowering must refuse.
var templateOracleRefused = []string{
	`{{ . }}`,
	`{{ .a.b }}`,
	`{{ range $i, $v := .x }}{{ end }}`,
	`{{ fromJson .x }}`,
	`{{ substr 1 2 .x }}`,
	`{{ title .x }}`,
	`{{ b64dec .x }}`,
	`{{ urldecode .x }}`,
	`{{ bytes .x }}`,
	`{{ duration .x }}`,
	`{{ now }}`,
	`{{ toDate "2006" .x }}`,
	`{{ unixToTime .x }}`,
	`{{ add .x 1 }}`,
	`{{ div 4 0 }}`,
	`{{ addf 1 2 }}`,
	`{{ printf "%5s" .x }}`,
	`{{ printf "%d" .x }}`,
	`{{ eq .x 1 }}`,
	`{{ Replace .x "" "y" -1 }}`,
	`{{ Replace .x .y "z" -1 }}`,
	`{{ regexReplaceAll "a*" .x "y" }}`,
	`{{ Trim .x "é" }}`,
	`{{ $x := 1 }}{{ $x = 2 }}`,
	`{{ 1.5 }}`,
	`{{ date "2006" .x }}`,
}

func TestTemplateMatchesReferenceLineFormat(t *testing.T) {
	time.Local = time.UTC

	db, err := sql.Open("chdb", "")
	if err != nil {
		t.Fatalf("open chdb: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec("CREATE TABLE tpl_rows (idx UInt32, labels Map(String, String), line String, ts DateTime64(9)) ENGINE = Memory"); err != nil {
		t.Fatalf("create: %v", err)
	}
	for i, r := range templateOracleRows {
		keys := make([]string, 0, len(r.labels))
		for k := range r.labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		mapArgs := []any{}
		mapSQL := "map("
		for j, k := range keys {
			if j > 0 {
				mapSQL += ", "
			}
			mapSQL += "?, ?"
			mapArgs = append(mapArgs, k, r.labels[k])
		}
		mapSQL += ")"
		args := append([]any{i}, mapArgs...)
		args = append(args, r.line, r.ts)
		if _, err := db.Exec("INSERT INTO tpl_rows SELECT ?, "+mapSQL+", ?, fromUnixTimestamp64Nano(toInt64(?))", args...); err != nil {
			t.Fatalf("seed row %d: %v", i, err)
		}
	}

	row := templateRow{
		field: func(name string) chplan.Expr {
			return &chplan.MapAccess{Map: &chplan.ColumnRef{Name: "labels"}, Key: &chplan.LitString{V: name}}
		},
		line: &chplan.ColumnRef{Name: "line"},
		ts:   &chplan.ColumnRef{Name: "ts"},
	}

	for _, tmpl := range templateOracleSupported {
		t.Run(tmpl, func(t *testing.T) {
			expr, err := compileTemplate(templateKind{name: "line"}, tmpl, row)
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			b := chsql.NewBuilder()
			if err := b.Expr(expr); err != nil {
				t.Fatalf("emit: %v", err)
			}
			exprSQL, args, err := b.Build()
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			rows, err := db.Query("SELECT idx, "+exprSQL+" FROM tpl_rows ORDER BY idx", args...)
			if err != nil {
				t.Fatalf("query: %v\nsql: %s", err, exprSQL)
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var idx int
				var got string
				if err := rows.Scan(&idx, &got); err != nil {
					t.Fatalf("scan: %v", err)
				}
				want := referenceLineFormat(t, tmpl, templateOracleRows[idx])
				if got != want {
					t.Errorf("row %d: clickhouse %q, reference %q\nsql: %s", idx, got, want, exprSQL)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("rows: %v", err)
			}
		})
	}

	for _, tmpl := range templateOracleRefused {
		t.Run("refused/"+tmpl, func(t *testing.T) {
			_, err := compileTemplate(templateKind{name: "line"}, tmpl, row)
			var te *TemplateError
			if !errors.As(err, &te) {
				t.Fatalf("compile accepted a construct it cannot reproduce (err %v)", err)
			}
		})
	}
}

// referenceLineFormat runs the template through the reference engine's
// own `| line_format` stage over one row.
func referenceLineFormat(t *testing.T, tmpl string, r templateOracleRow) string {
	t.Helper()
	q := fmt.Sprintf("{__oracle__=\"x\"} | line_format `%s`", tmpl)
	expr, err := lokisyntax.ParseLogSelector(q, true)
	if err != nil {
		t.Fatalf("reference parse %q: %v", q, err)
	}
	p, err := expr.Pipeline()
	if err != nil {
		t.Fatalf("reference pipeline %q: %v", q, err)
	}
	lbls := map[string]string{"__oracle__": "x"}
	for k, v := range r.labels {
		lbls[k] = v
	}
	sp := p.ForStream(labels.FromMap(lbls))
	line, res, ok := sp.ProcessString(r.ts, r.line, labels.EmptyLabels())
	if !ok {
		t.Fatalf("reference dropped the row")
	}
	if e := res.Labels().Get("__error__"); e != "" {
		t.Fatalf("reference failed the template: %s %s", e, res.Labels().Get("__error_details__"))
	}
	return line
}
