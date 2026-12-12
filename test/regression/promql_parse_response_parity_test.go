package regression

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	promparser "github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/compatibility/prometheus/parseparity"
	"github.com/tsouza/cerberus/compatibility/prometheus/querycorpus"
	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/promql/promparse"
	"github.com/tsouza/cerberus/internal/schema"
)

// parseGateReferenceServer is the compatibility reference server whose
// parser options the parse-response gate predicts with: the one that reads
// unquoted Unicode and dotted names, as cerberus does.
const parseGateReferenceServer = "prometheus-unquoted-names"

// TestPromQLParseResponsesMatchThePinnedParser sends every query of the
// generated parse corpus (parseparity.Corpus) and of the compatibility
// corpus to cerberus's /api/v1/query, /query_range, /parse_query and
// /format_query, and compares each answer's verdict, status, errorType,
// error text and formatted query with the answer the pinned parser and
// engine give in process (parseparity.Model), under the parser options of
// the reference server parseGateReferenceServer with the differences
// recordedParserOptionDifferences decides applied.
func TestPromQLParseResponsesMatchThePinnedParser(t *testing.T) {
	t.Parallel()
	model := parseparity.NewModel(parseGateReferenceOptions(t))
	srv := httptest.NewServer(parseGateCerberus())
	t.Cleanup(srv.Close)

	queries := append(parseparity.Corpus(), compatCorpusQueries(t)...)
	for _, d := range runParseGate(t, srv.URL, model, queries) {
		t.Error(d)
	}
}

// TestPromQLParseResponseGateFailsOnASeededDivergence pins that the gate
// reports a divergence in each compared field: cerberus's answers are
// rewritten on the way out, one field at a time, and the gate must name
// that field.
func TestPromQLParseResponseGateFailsOnASeededDivergence(t *testing.T) {
	t.Parallel()
	model := parseparity.NewModel(parseGateReferenceOptions(t))
	refused, accepted := `sum(foo`, `sum(foo)`
	for _, tc := range []struct {
		field    string
		query    string
		endpoint parseparity.Endpoint
		seed     func(status int, body string) (int, string)
	}{
		{parseparity.FieldVerdict, refused, parseparity.Query, func(int, string) (int, string) {
			return http.StatusOK, `{"status":"success","data":{"resultType":"vector","result":[]}}`
		}},
		{parseparity.FieldStatus, refused, parseparity.ParseQuery, func(_ int, body string) (int, string) {
			return http.StatusUnprocessableEntity, body
		}},
		{parseparity.FieldErrorType, refused, parseparity.QueryRange, func(status int, body string) (int, string) {
			return status, strings.Replace(body, `"bad_data"`, `"execution"`, 1)
		}},
		{parseparity.FieldError, refused, parseparity.FormatQuery, func(status int, body string) (int, string) {
			return status, strings.Replace(body, `invalid parameter \"query\": `, "", 1)
		}},
		{parseparity.FieldFormatted, accepted, parseparity.FormatQuery, func(status int, body string) (int, string) {
			return status, strings.Replace(body, `sum(foo)`, `sum (foo)`, 1)
		}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(seedDivergence(parseGateCerberus(), tc.endpoint, tc.seed))
			t.Cleanup(srv.Close)
			got := runParseGate(t, srv.URL, model, []string{tc.query})
			if !slices.ContainsFunc(got, func(d string) bool {
				return strings.Contains(d, string(tc.endpoint)+" "+strconv.Quote(tc.query)+": "+tc.field+" ")
			}) {
				t.Fatalf("a seeded %s divergence on %s %q was not reported; the gate reported %v", tc.field, tc.endpoint, tc.query, got)
			}
		})
	}
}

// parseGateReferenceOptions returns parseGateReferenceServer's parser
// options with every difference recordedParserOptionDifferences records for
// it set to cerberus's value: each is a decided difference, which
// TestPromQLParserOptionsMatchTheReferences already gates.
func parseGateReferenceOptions(t *testing.T) promparser.Options {
	t.Helper()
	opts := serverParserOptions(t, parseGateReferenceServer, serverFlagOptions(t))
	cerberus := reflect.ValueOf(promparse.Options())
	v := reflect.ValueOf(&opts).Elem()
	for _, r := range recordedParserOptionDifferences {
		if r.server == parseGateReferenceServer {
			v.FieldByName(r.option).Set(cerberus.FieldByName(r.option))
		}
	}
	return opts
}

// parseGateCerberus is cerberus's Prometheus API over a querier that
// answers every statement with no rows.
func parseGateCerberus() http.Handler {
	mux := http.NewServeMux()
	prom.New(&promStub{}, schema.DefaultOTelMetrics(), slog.New(slog.DiscardHandler)).Mount(mux)
	return mux
}

// compatCorpusQueries returns every query of the compatibility corpus, each
// `{{.var}}` placeholder expanded to its representative value.
func compatCorpusQueries(t *testing.T) []string {
	t.Helper()
	_, cases, err := querycorpus.Load(compatCorpusDir)
	if err != nil {
		t.Fatalf("load %s: %v", compatCorpusDir, err)
	}
	used := map[string]bool{}
	out := make([]string, 0, len(cases))
	for _, c := range cases {
		out = append(out, expandCorpusVariants(t, c.Query, used))
	}
	return out
}

// runParseGate asks the server at base and the model every query on every
// endpoint and returns one line per divergence.
func runParseGate(t *testing.T, base string, model *parseparity.Model, queries []string) []string {
	t.Helper()
	type job struct {
		ep    parseparity.Endpoint
		query string
	}
	jobs := make(chan job)
	var (
		mu  sync.Mutex
		out []string
		wg  sync.WaitGroup
	)
	report := func(line string) {
		mu.Lock()
		defer mu.Unlock()
		out = append(out, line)
	}
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for j := range jobs {
				got, err := parseparity.Ask(context.Background(), http.DefaultClient, base, j.ep, j.query)
				if err != nil {
					report(fmt.Sprintf("%s %q: %v", j.ep, j.query, err))
					continue
				}
				for _, d := range parseparity.Compare(j.ep, model.Predict(j.ep, j.query), got) {
					report(fmt.Sprintf("%s %q: %s reference %q, cerberus %q", j.ep, j.query, d.Field, d.Reference, d.Cerberus))
				}
			}
		})
	}
	for _, q := range queries {
		for _, ep := range parseparity.Endpoints {
			jobs <- job{ep, q}
		}
	}
	close(jobs)
	wg.Wait()
	slices.Sort(out)
	return out
}

// seedDivergence rewrites next's answers on ep with seed.
func seedDivergence(next http.Handler, ep parseparity.Endpoint, seed func(status int, body string) (int, string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != string(ep) {
			next.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		raw, _ := io.ReadAll(rec.Result().Body)
		status, body := seed(rec.Code, string(raw))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
}
