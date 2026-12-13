package prom_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	promparser "github.com/prometheus/prometheus/promql/parser"
)

// TestKeywordThenNumberReadsAsDefault sends every keyword of the PromQL
// lexer, in lower and upper case, followed directly by ".5" — alone, after
// a selector and after a comparison — to /api/v1/format_query, and requires
// the answer of Prometheus's default parser for the same text: the keyword
// and then the number .5, never a metric named `<keyword>.5` (#4227).
func TestKeywordThenNumberReadsAsDefault(t *testing.T) {
	t.Parallel()

	def := promparser.NewParser(promparser.Options{EnableExperimentalFunctions: true})
	srv := newServer(&stubQuerier{})
	t.Cleanup(srv.Close)

	var keywords []string
	for _, kw := range promparser.Keywords() {
		// An entry of the lexer's keyword table lexes as its own item (an
		// operator, an aggregator, a modifier keyword, or a number for inf
		// and nan); the `(` makes fill, fill_left and fill_right keywords
		// too. Histogram-descriptor and counter-reset words lex as names
		// outside a series description.
		l := promparser.Lex(kw + "(")
		var it promparser.Item
		l.NextItem(&it)
		if it.Typ != promparser.IDENTIFIER && it.Typ != promparser.METRIC_IDENTIFIER {
			keywords = append(keywords, kw)
		}
	}
	slices.Sort(keywords)
	for _, want := range []string{"atan2", "bool", "by", "fill", "offset", "on", "sum", "inf", "step"} {
		if !slices.Contains(keywords, want) {
			t.Fatalf("the lexer's keyword table %v lacks %q", keywords, want)
		}
	}

	for _, kw := range keywords {
		for _, spelling := range []string{kw, strings.ToUpper(kw)} {
			for _, query := range []string{spelling + ".5", "foo " + spelling + ".5", "1 > " + spelling + ".5"} {
				t.Run(query, func(t *testing.T) {
					t.Parallel()
					want := strconv.Itoa(http.StatusOK) + " "
					if expr, err := def.ParseExpr(query); err != nil {
						want = strconv.Itoa(http.StatusBadRequest) + ` invalid parameter "query": ` + err.Error()
					} else {
						want += expr.Pretty(0)
					}
					if got := formatQueryAnswer(t, srv.URL, query); got != want {
						t.Fatalf("/format_query answers %q, Prometheus's default parser %q", got, want)
					}
				})
			}
		}
	}
}

// formatQueryAnswer is the status and the formatted query or error text
// /api/v1/format_query answers for query.
func formatQueryAnswer(t *testing.T, base, query string) string {
	t.Helper()
	resp, err := http.PostForm(base+"/api/v1/format_query", url.Values{"query": {query}}) //nolint:noctx // test-local server
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp)
	var env struct {
		Data  string `json:"data"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if resp.StatusCode == http.StatusOK {
		return strconv.Itoa(resp.StatusCode) + " " + env.Data
	}
	return strconv.Itoa(resp.StatusCode) + " " + env.Error
}
