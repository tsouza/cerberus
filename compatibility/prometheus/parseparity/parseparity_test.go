package parseparity

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/promql/parser"
)

// testOptions are the parser options of the reference that reads unquoted
// names: the compatibility lane's prometheus-unquoted-names server.
var testOptions = parser.Options{EnableExperimentalFunctions: true, EnableUnquotedUTF8Names: true}

// TestPredict_UpstreamAnswers pins the model on each endpoint: a parse error
// and a query-construction error are 400 bad_data in the `query` envelope,
// a query the engine builds is "accepted" on /query and /query_range, and
// /format_query answers Pretty(0).
func TestPredict_UpstreamAnswers(t *testing.T) {
	t.Parallel()
	m := NewModel(testOptions)
	refused := func(text string) Answer {
		return Answer{Status: http.StatusBadRequest, ErrorType: "bad_data", Error: `invalid parameter "query": ` + text}
	}
	for _, tc := range []struct {
		ep    Endpoint
		query string
		want  Answer
	}{
		{Query, `sum(foo`, refused(`1:8: parse error: unclosed left parenthesis`)},
		{QueryRange, `sum(foo`, refused(`1:8: parse error: unclosed left parenthesis`)},
		{ParseQuery, ``, refused(`unknown position: parse error: no expression found in input`)},
		{FormatQuery, `# c`, refused(`1:1: parse error: no expression found in input`)},
		{QueryRange, `foo[5m]`, refused(`invalid expression type "range vector" for range query, must be Scalar or instant Vector`)},
		{Query, `foo[2m-2m]`, refused(`4:9: duration must be greater than 0`)},
		{Query, `foo[5m]`, Answer{}},
		{QueryRange, `sum(foo)`, Answer{}},
		{ParseQuery, `sum(foo)`, Answer{Status: http.StatusOK}},
		{FormatQuery, `sum( foo )`, Answer{Status: http.StatusOK, Formatted: `sum(foo)`}},
	} {
		if got := m.Predict(tc.ep, tc.query); got != tc.want {
			t.Errorf("Predict(%s, %q) = %+v, want %+v", tc.ep, tc.query, got, tc.want)
		}
	}
}

// TestCompare_EachField pins which fields Compare reads: every field when
// either answer refuses, the status and the formatted query of an accepted
// /parse_query or /format_query, and the verdict alone of an accepted
// /query or /query_range, whose status the evaluation decides.
func TestCompare_EachField(t *testing.T) {
	t.Parallel()
	refused := Answer{Status: http.StatusBadRequest, ErrorType: "bad_data", Error: "e"}
	fields := func(ds []Divergence) []string {
		out := []string{}
		for _, d := range ds {
			out = append(out, d.Field)
		}
		return out
	}
	for _, tc := range []struct {
		name     string
		ep       Endpoint
		ref, got Answer
		want     []string
	}{
		{"equal refusals", Query, refused, refused, []string{}},
		{"accepted vs refused", Query, Answer{}, refused, []string{FieldVerdict, FieldStatus, FieldErrorType, FieldError}},
		{"status", ParseQuery, refused, Answer{Status: http.StatusUnprocessableEntity, ErrorType: "bad_data", Error: "e"}, []string{FieldVerdict, FieldStatus}},
		{"errorType", QueryRange, refused, Answer{Status: http.StatusBadRequest, ErrorType: "execution", Error: "e"}, []string{FieldErrorType}},
		{"error", FormatQuery, refused, Answer{Status: http.StatusBadRequest, ErrorType: "bad_data", Error: "f"}, []string{FieldError}},
		{"formatted", FormatQuery, Answer{Status: http.StatusOK, Formatted: "a"}, Answer{Status: http.StatusOK, Formatted: "b"}, []string{FieldFormatted}},
		{"evaluation status not judged", Query, Answer{}, Answer{Status: http.StatusUnprocessableEntity, ErrorType: "execution"}, []string{}},
		{"accepted parse status judged", ParseQuery, Answer{Status: http.StatusOK}, Answer{Status: http.StatusInternalServerError}, []string{FieldStatus}},
	} {
		if got := fields(Compare(tc.ep, tc.ref, tc.got)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: Compare reports %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestAsk_SendsTheFixedInstantsAndReadsTheEnvelope pins the request each
// endpoint is sent and the answer read back.
func TestAsk_SendsTheFixedInstantsAndReadsTheEnvelope(t *testing.T) {
	t.Parallel()
	var forms []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		forms = append(forms, r.PostForm)
		if r.URL.Path == string(FormatQuery) {
			_, _ = io.WriteString(w, `{"status":"success","data":"up"}`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"status":"error","errorType":"bad_data","error":"x"}`)
	}))
	t.Cleanup(srv.Close)
	for _, ep := range Endpoints {
		got, err := Ask(context.Background(), srv.Client(), srv.URL, ep, "up")
		if err != nil {
			t.Fatal(err)
		}
		want := Answer{Status: http.StatusBadRequest, ErrorType: "bad_data", Error: "x"}
		if ep == FormatQuery {
			want = Answer{Status: http.StatusOK, Formatted: "up"}
		}
		if got != want {
			t.Errorf("Ask(%s) = %+v, want %+v", ep, got, want)
		}
	}
	if forms[0].Get("time") != "1700000000" || forms[1].Get("start") != "1699996400" || forms[1].Get("step") != "60" {
		t.Errorf("requests carried %v", forms)
	}
	if _, err := ReadAnswer(Query, http.StatusBadGateway, strings.NewReader("<html>")); err == nil {
		t.Error("ReadAnswer read a body that is no Prometheus envelope")
	}
}

// TestCorpus_MixesCommentsQuotesAndStrings pins the generated corpus: fixed
// across calls, of the documented size, and with queries that put a
// comment, a quote of each kind and a string literal in one query.
func TestCorpus_MixesCommentsQuotesAndStrings(t *testing.T) {
	t.Parallel()
	a, b := Corpus(), Corpus()
	if !slices.Equal(a, b) {
		t.Fatal("Corpus differs between calls")
	}
	if len(a) != len(edgeCases)+corpusSize {
		t.Fatalf("Corpus has %d queries, want %d", len(a), len(edgeCases)+corpusSize)
	}
	mixed := 0
	for _, q := range a {
		if strings.Contains(q, "#") && strings.Contains(q, "\n") && strings.ContainsAny(q, "\"'`") {
			mixed++
		}
	}
	if mixed < corpusSize/10 {
		t.Fatalf("only %d queries mix a comment with quotes", mixed)
	}
}

// TestServerParserOptions_ReadsTheComposeFlags pins the options of both
// compatibility reference servers, read from their compose flags.
func TestServerParserOptions_ReadsTheComposeFlags(t *testing.T) {
	t.Parallel()
	flags, _, err := FlagOptions()
	if err != nil {
		t.Fatal(err)
	}
	const compose = "../docker-compose.yml"
	for server, want := range map[string]parser.Options{
		"prometheus":                {EnableExperimentalFunctions: true},
		"prometheus-unquoted-names": testOptions,
	} {
		got, err := ServerParserOptions(compose, server, flags)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s parses with %+v, want %+v", server, got, want)
		}
	}
	if _, err := ServerParserOptions(compose, "no-such-service", flags); err == nil {
		t.Error("an unknown service has options")
	}
}
