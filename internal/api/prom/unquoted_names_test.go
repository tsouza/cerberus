package prom_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	promparser "github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/promql/promparse"
)

// TestUnquotedNames_ParseAsQuotedForm pins what an unquoted dotted name
// means: every selector in the unquoted spelling carries exactly the label
// matchers of the quoted spelling, so the two select the same series, and
// every grouping and matching list holds the same labels.
func TestUnquotedNames_ParseAsQuotedForm(t *testing.T) {
	t.Parallel()

	p := promparse.New()
	for _, tc := range []struct{ unquoted, quoted string }{
		{`http.server.request.duration`, `{__name__="http.server.request.duration"}`},
		{`rate(http.server.request.duration[5m])`, `rate({__name__="http.server.request.duration"}[5m])`},
		{`sum by (le) (rate(http.server.request.duration_bucket[5m]))`, `sum by (le) (rate({__name__="http.server.request.duration_bucket"}[5m]))`},
		{`a.b.c + x.y.z`, `{__name__="a.b.c"} + {__name__="x.y.z"}`},
		{`http.server.request.duration{job="api"}`, `{__name__="http.server.request.duration",job="api"}`},
		{`http.server.request.duration{}`, `{__name__="http.server.request.duration"}`},
		{`http.server.request.duration{job="api",code=~"5.."}`, `{__name__="http.server.request.duration",job="api",code=~"5.."}`},
		{`histogram_quantile(0.95, sum by (le) (rate(http.server.duration_bucket{job="api"}[5m])))`, `histogram_quantile(0.95, sum by (le) (rate({__name__="http.server.duration_bucket",job="api"}[5m])))`},
		{`up{job="my.api.service"}`, `{__name__="up",job="my.api.service"}`},
		{"up{job=`my.api.service`}", `{__name__="up",job="my.api.service"}`},
		{`foo{service.name="api"}`, `foo{"service.name"="api"}`},
		{`sum by (service.name) (foo)`, `sum by ("service.name") (foo)`},
		{`foo + on (service.name) group_left (team.name) bar`, `foo + on ("service.name") group_left ("team.name") bar`},
		{`温度{場所="東京"}`, `{"温度","場所"="東京"}`},
		{"up # it's a comment\n+ http.server.duration", `up + {__name__="http.server.duration"}`},
		{"# don't count health checks\nfoo{path=~'a|b.c'}", `foo{path=~"a|b.c"}`},
		{"# the \"main panel\nfoo{path=~\"a|b.c\"}", `foo{path=~"a|b.c"}`},
		{"# it's\nlabel_replace(up, \"dst\", \"$1\", \"src\", \"a.b(.*)\")", `label_replace(up, "dst", "$1", "src", "a.b(.*)")`},
	} {
		t.Run(tc.unquoted, func(t *testing.T) {
			t.Parallel()
			got, err := p.ParseExpr(tc.unquoted)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", tc.unquoted, err)
			}
			want, err := p.ParseExpr(tc.quoted)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", tc.quoted, err)
			}
			if g, w := selectorsAndLabelLists(got), selectorsAndLabelLists(want); !slices.Equal(g, w) {
				t.Fatalf("%q parses to\n  %v\nwant the parse of %q:\n  %v", tc.unquoted, g, tc.quoted, w)
			}
		})
	}
}

// selectorsAndLabelLists renders every vector selector's sorted matchers and
// every grouping or matching list of expr, in walk order, together with the
// node kinds, so two expressions compare equal exactly when they have the
// same shape, select the same series and group by the same labels.
func selectorsAndLabelLists(expr promparser.Expr) []string {
	var out []string
	promparser.Inspect(expr, func(n promparser.Node, _ []promparser.Node) error {
		switch n := n.(type) {
		case *promparser.VectorSelector:
			ms := make([]string, 0, len(n.LabelMatchers))
			for _, m := range n.LabelMatchers {
				ms = append(ms, labels.MustNewMatcher(m.Type, m.Name, m.Value).String())
			}
			slices.Sort(ms)
			out = append(out, "selector"+strings.Join(ms, ","))
		case *promparser.AggregateExpr:
			out = append(out, "aggregate "+n.Op.String()+" "+strings.Join(n.Grouping, ","))
		case *promparser.BinaryExpr:
			s := "binary " + n.Op.String()
			if vm := n.VectorMatching; vm != nil {
				s += " " + strings.Join(vm.MatchingLabels, ",") + " / " + strings.Join(vm.Include, ",")
			}
			out = append(out, s)
		case *promparser.Call:
			out = append(out, "call "+n.Func.Name)
		case *promparser.StringLiteral:
			out = append(out, "string "+n.Val)
		case *promparser.NumberLiteral:
			out = append(out, "number "+n.String())
		}
		return nil
	})
	return out
}

// referenceParseErrorPrefix is the text Prometheus's HTTP layer puts before
// a query parse error; cerberus answers the parse error without it (#4198).
const referenceParseErrorPrefix = `invalid parameter "query": `

// TestUnquotedNames_ReferenceAnswers drives the queries of #4199 and #4227
// through /api/v1/query, /api/v1/parse_query and /api/v1/format_query and
// requires the status and body prom/prometheus:v3.16.0 answers for the same
// text. A row tagged unquoted is the server's answer with
// --enable-feature=promql-unquoted-utf8-names, the flag the compatibility
// reference runs with. A row tagged default is the server's answer without
// the flag: a keyword followed by a dot and a digit reads as the keyword and
// a number there and in cerberus (docs/coverage.md § "PromQL: unquoted names
// (cerberus extension)"). Every error position is a position in the text
// the client sent.
func TestUnquotedNames_ReferenceAnswers(t *testing.T) {
	t.Parallel()

	srv := newServer(&stubQuerier{})
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		reference string // the server configuration the row's answer comes from
		endpoint  string
		query     string
		status    int
		// For a 200: the `/format_query` data, or the `/parse_query` data
		// as JSON. For a 400: the server's error text.
		want string
	}{
		{"unquoted", "query", "http.server.duration + )", http.StatusBadRequest, referenceParseErrorPrefix + `1:25: parse error: unexpected right parenthesis ')'`},
		{"unquoted", "parse_query", "http.server.duration + )", http.StatusBadRequest, referenceParseErrorPrefix + `1:25: parse error: unexpected right parenthesis ')'`},
		{"unquoted", "format_query", "sum by (service.name) (up)", http.StatusOK, `sum by (service.name) (up)`},
		{"unquoted", "format_query", "sum by (\"service.name\") (up)", http.StatusOK, `sum by (service.name) (up)`},
		{"unquoted", "format_query", "up # it's a comment\n+ http.server.duration", http.StatusOK, `up + http.server.duration`},
		{"unquoted", "format_query", "# don't count health checks\nfoo{path=~'a|b.c'}", http.StatusOK, `foo{path=~"a|b.c"}`},
		{"unquoted", "parse_query", "# don't count health checks\nfoo{path=~'a|b.c'}", http.StatusOK, `{"anchored":false,"matchers":[{"name":"path","type":"=~","value":"a|b.c"},{"name":"__name__","type":"=","value":"foo"}],"name":"foo","offset":0,"offsetExpr":null,"smoothed":false,"startOrEnd":null,"timestamp":null,"type":"vectorSelector"}`},
		{"unquoted", "parse_query", "http.server.duration + foo", http.StatusOK, `{"bool":false,"lhs":{"anchored":false,"matchers":[{"name":"__name__","type":"=","value":"http.server.duration"}],"name":"http.server.duration","offset":0,"offsetExpr":null,"smoothed":false,"startOrEnd":null,"timestamp":null,"type":"vectorSelector"},"matching":{"card":"one-to-one","fillValues":{"lhs":null,"rhs":null},"include":[],"labels":[],"on":false},"op":"+","rhs":{"anchored":false,"matchers":[{"name":"__name__","type":"=","value":"foo"}],"name":"foo","offset":0,"offsetExpr":null,"smoothed":false,"startOrEnd":null,"timestamp":null,"type":"vectorSelector"},"type":"binaryExpr"}`},
		{"unquoted", "format_query", "# the \"main panel\nfoo{path=~\"a|b.c\"}", http.StatusOK, `foo{path=~"a|b.c"}`},
		{"unquoted", "format_query", "# it's\nlabel_replace(up, \"dst\", \"$1\", \"src\", \"a.b(.*)\")", http.StatusOK, `label_replace(up, "dst", "$1", "src", "a.b(.*)")`},
		{"unquoted", "format_query", `foo{a.b="x"}`, http.StatusOK, `foo{a.b="x"}`},
		{"unquoted", "query", "foo a.b", http.StatusBadRequest, referenceParseErrorPrefix + `1:5: parse error: unexpected identifier "a.b"`},
		{"unquoted", "query", "time() a.b", http.StatusBadRequest, referenceParseErrorPrefix + `1:8: parse error: unexpected identifier "a.b"`},
		{"unquoted", "query", "sum by (a:b) (x)", http.StatusBadRequest, referenceParseErrorPrefix + `1:9: parse error: invalid label name for grouping: "a:b"`},
		{"default", "format_query", "foo > bool.5", http.StatusOK, `foo > bool 0.5`},
		{"default", "format_query", "1 > bool.5", http.StatusOK, `1 > bool 0.5`},
		{"default", "format_query", "foo offset.5", http.StatusOK, `foo offset 500ms`},
		{"default", "format_query", "time() atan2.5", http.StatusOK, `time() atan2 0.5`},
	} {
		t.Run(tc.endpoint+"/"+tc.query, func(t *testing.T) {
			t.Parallel()
			resp, err := http.PostForm(srv.URL+"/api/v1/"+tc.endpoint, url.Values{"query": {tc.query}}) //nolint:noctx // test-local server
			if err != nil {
				t.Fatal(err)
			}
			body := readBody(t, resp)
			if resp.StatusCode != tc.status {
				t.Fatalf("status %d, want %d (reference: %s); body=%s", resp.StatusCode, tc.status, tc.reference, body)
			}
			var env struct {
				Data  json.RawMessage `json:"data"`
				Error string          `json:"error"`
			}
			if err := json.Unmarshal([]byte(body), &env); err != nil {
				t.Fatalf("decode %s: %v", body, err)
			}
			if tc.status != http.StatusOK {
				if want := strings.TrimPrefix(tc.want, referenceParseErrorPrefix); env.Error != want {
					t.Fatalf("error %q, want %q (reference: %s)", env.Error, want, tc.reference)
				}
				return
			}
			if tc.endpoint == "parse_query" {
				var got, want any
				if err := json.Unmarshal(env.Data, &got); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("parse_query %s, want %s (reference: %s)", env.Data, tc.want, tc.reference)
				}
				return
			}
			var formatted string
			if err := json.Unmarshal(env.Data, &formatted); err != nil {
				t.Fatalf("decode data %s: %v", env.Data, err)
			}
			if formatted != tc.want {
				t.Fatalf("format_query %q, want %q (reference: %s)", formatted, tc.want, tc.reference)
			}
		})
	}
}
