// Command metadata-parity is the differential harness for the
// Prometheus metadata endpoints' `match[]` selector grammar
// (`/api/v1/series`, `/api/v1/labels`, `/api/v1/label/<name>/values`).
//
// #1487 fixed cerberus's `match[]` parsing on these endpoints to use
// upstream's ParseMetricSelector grammar (a bare instant-vector
// selector only) instead of the general ParseExpr grammar, so a
// selector upstream rejects — a range-vector call, `offset`, `@`, an
// aggregation, or the empty `{}` selector — now 400s in cerberus too
// (internal/api/prom/handler.go's parseMatchSelector +
// requireNonEmptyMatcher). That fix is pinned by
// internal/api/prom/metadata_test.go's matchSelectorRejectedShapes
// table, but ONLY as a handler-level unit test against the documented
// upstream contract — not as a live differential diff against a real
// reference Prometheus. #1729 closes that gap: this driver fires the
// SAME shape set the unit tests pin at both a reference Prometheus and
// cerberus, so a future regression (someone reverting to ParseExpr, or
// a new metadata endpoint acquiring the same bug) fails a compatibility
// gate instead of passing every currently-required one.
//
// This mirrors compatibility/loki/cmd/loki-compliance-tester/
// status_parity.go's comparison granularity — a small, fixed case
// table, each entry asserting BOTH backends return the exact SAME
// expected status for a given request shape — but is packaged as its
// own hard-failing driver (mirroring
// compatibility/cmd/rejection-parity's exit semantics) rather than
// folded into a report-only corpus pass: there is no cerberus-owned
// "compliance-tester" binary on the Prometheus side to fold into (the
// Prometheus lane drives the upstream-owned promql-compliance-tester
// for the noisy /query and /query_range corpus), and the whole point
// of this gap is a small, deliberately-chosen, uncontroversial case set
// that should fail the build the moment it regresses.
//
// The driver also compares ANSWERS, not only statuses, for `__name__`
// matchers over the seeded window: the seeder writes one series per
// stored metric-name form a regex `__name__` matcher reads (Prometheus
// grammar, OTel-dotted, non-ASCII), and every dataShapes request must
// return the same label names, or label values, from both backends. A
// stored name holding invalid UTF-8 has no reference answer — Prometheus
// accepts no such name — and is held to Go's regexp by the chDB round-trips
// and test/regexjit instead.
//
// query_exemplars (also named in #1729's title) is deliberately NOT
// covered here: its parse boundary is a structurally different
// contract (a `query=` parameter parsed with the general ParseExpr
// grammar, whose every vector selector is extracted the way upstream's
// parser.ExtractSelectors does in internal/api/prom/exemplars.go, not
// match[]'s ParseMetricSelector), its required-parameter shape differs
// (mandatory `start`/`end`, no bare-window default), and — unlike the
// map[] endpoints — any expression, `offset` and `@` included, is valid
// there on both backends, so the case table this driver deliberately
// keeps in lock-step with the match[] unit tests does not transfer. Exercising it soundly would
// also need the reference container's exemplar-storage feature state
// confirmed live — this environment cannot run the compose stack (see
// docs/test-strategy.md's CI-only compat lanes). #1729 stays open for
// that endpoint.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "metadata-parity: %v\n", err)
		os.Exit(1)
	}
}

// metadataEndpoint is one of the three match[]-driven metadata routes
// this driver targets.
type metadataEndpoint struct {
	desc string
	path string
}

// metadataEndpoints are the three endpoints #1487 fixed match[] parsing
// on. label_values targets an arbitrary label name ("job") — the
// selector grammar rejection happens before the name is ever resolved
// against data, so which name is used doesn't matter, mirroring
// TestLabelValues_MatchSelectorRejectsNonSelector's choice.
func metadataEndpoints() []metadataEndpoint {
	return []metadataEndpoint{
		{desc: "series", path: "/api/v1/series"},
		{desc: "labels", path: "/api/v1/labels"},
		{desc: "label_values", path: "/api/v1/label/job/values"},
	}
}

// matchShape is one match[] value this driver fires at every endpoint,
// paired with the status BOTH backends must answer with.
type matchShape struct {
	desc   string
	value  string
	expect int
}

// matchShapes is kept in lock-step with
// internal/api/prom/metadata_test.go's matchSelectorRejectedShapes
// table (the range-vector call, offset, @, and aggregation shapes) plus
// the empty `{}` selector handler.go's requireNonEmptyMatcher rejects
// and one syntactically valid selector that must be ACCEPTED — so this
// driver's shape set and the unit tests' shape set can't silently
// drift apart. None of these shapes' outcomes depend on the seeded
// fixture: both backends decide at the parse/matcher-emptiness boundary
// before ever touching storage, exactly like status_parity.go's two
// cases.
func matchShapes() []matchShape {
	return []matchShape{
		{
			desc:   "valid selector",
			value:  "cerberus_metadata_parity_probe",
			expect: http.StatusOK,
		},
		{
			desc:   "empty {} selector",
			value:  "{}",
			expect: http.StatusBadRequest,
		},
		{
			desc:   "range-vector call",
			value:  "rate(http_requests_total[5m])",
			expect: http.StatusBadRequest,
		},
		{
			desc:   "offset modifier",
			value:  "foo offset 1h",
			expect: http.StatusBadRequest,
		},
		{
			desc:   "@ modifier",
			value:  "foo @ 1600000000",
			expect: http.StatusBadRequest,
		},
		{
			desc:   "aggregation",
			value:  "sum(foo)",
			expect: http.StatusBadRequest,
		},
	}
}

// dataShape is one match[] request whose answer, not only its status,
// both backends must agree on: the same label names, or the same label
// values, over the seeded fixture's window.
type dataShape struct {
	desc     string
	path     string
	matchers []string
	// selectsNothing marks a shape no seeded series matches: both backends
	// must answer no data at all, rather than the same non-empty data.
	selectsNothing bool
}

// metaNamesJob and metaNamesFormLabel are the job and per-series label the
// seeder writes on its compat_meta_* families (compatibility/prometheus/
// cmd/seed): one gauge series per stored-name form the regex `__name__`
// matcher reads — Prometheus grammar (compat_meta_plain), OTel-dotted
// (compat.meta.dotted) and non-ASCII (compat_méta_utf8).
const (
	metaNamesJob       = "metadata_names"
	metaNamesFormLabel = "form"
)

// dataShapes are the `__name__` matcher shapes whose answers both backends
// must agree on, each on /api/v1/labels and on
// /api/v1/label/<metaNamesFormLabel>/values: an exact name, regexes reading
// each stored-name form as written, a regex beside a label matcher, a
// negated regex, several match[] at once, and a name no series carries,
// which both answer with no label at all. A regex reading a name only
// through cerberus's metric-name-grammar normalisation has no reference
// answer, and none is asked for here.
//
// On /api/v1/label/__name__/values the shapes selecting the Prometheus-
// grammar and the non-ASCII names are asked too: both backends spell those
// names as stored. An OTel-dotted name is spelled in the Prometheus grammar
// by cerberus and as stored by the reference, so no shape selecting it is
// asked there.
func dataShapes() []dataShape {
	selectors := []struct {
		desc           string
		matchers       []string
		selectsNothing bool
	}{
		{"exact name", []string{`{__name__="compat_meta_plain"}`}, false},
		{"regex over every form", []string{`{__name__=~"compat.m.?.?ta.*"}`}, false},
		{"regex reading a dotted name", []string{`{__name__=~"compat\\.meta\\..*"}`}, false},
		{"regex reading a non-ASCII name", []string{`{__name__=~"compat_m.ta_utf8"}`}, false},
		{"regex beside a label matcher", []string{`{__name__=~"compat.*", ` + metaNamesFormLabel + `!="plain"}`}, false},
		{"negated regex", []string{`{__name__!~"compat_meta_plain", job="` + metaNamesJob + `"}`}, false},
		{"several match[]", []string{`{__name__="compat_meta_plain"}`, `{__name__=~"compat.meta.dotted"}`}, false},
		{"a name with no series", []string{`nonexistent_metadata_metric`}, true},
	}
	nameSelectors := []struct {
		desc     string
		matchers []string
	}{
		{"exact name", []string{`{__name__="compat_meta_plain"}`}},
		{"exact non-ASCII name", []string{`{__name__="compat_méta_utf8"}`}},
		{"regex reading a non-ASCII name", []string{`{__name__=~"compat_m.ta_utf8"}`}},
		{"several match[]", []string{`{__name__="compat_meta_plain"}`, `{__name__=~"compat_m.ta_u.*"}`}},
	}
	out := make([]dataShape, 0, 2*len(selectors)+len(nameSelectors))
	for _, sel := range selectors {
		out = append(
			out,
			dataShape{desc: "labels: " + sel.desc, path: "/api/v1/labels", matchers: sel.matchers, selectsNothing: sel.selectsNothing},
			dataShape{desc: "label values: " + sel.desc, path: "/api/v1/label/" + metaNamesFormLabel + "/values", matchers: sel.matchers, selectsNothing: sel.selectsNothing},
		)
	}
	for _, sel := range nameSelectors {
		out = append(out, dataShape{desc: "metric names: " + sel.desc, path: "/api/v1/label/__name__/values", matchers: sel.matchers})
	}
	return out
}

// The verdicts a CaseResult carries; see CaseResult.Verdict.
const (
	verdictParity    = "parity"
	verdictMismatch  = "mismatch"
	verdictHardError = "hard_error"
)

// CaseResult is one (endpoint, shape) pair's outcome on both backends.
type CaseResult struct {
	Endpoint string `json:"endpoint"`
	Shape    string `json:"shape"`
	Match    string `json:"match"`

	RefStatus      int `json:"refStatus"`
	CerberusStatus int `json:"cerberusStatus"`
	Expect         int `json:"expect"`

	// Verdict: verdictParity (both backends answered `expect`), verdictMismatch
	// (at least one backend diverged from `expect` — a real bug, never
	// an allow-list entry), or verdictHardError (transport failure or a 5xx
	// on either side — infrastructure, not a parity verdict).
	Verdict string `json:"verdict"`
	Detail  string `json:"detail,omitempty"`
}

// Report is the on-disk JSON artifact.
type Report struct {
	Total     int          `json:"total"`
	Parity    int          `json:"parity"`
	Mismatch  int          `json:"mismatch"`
	HardError int          `json:"hardError"`
	Cases     []CaseResult `json:"cases"`
}

// Fatal reports whether any case mismatched its expected status on
// either backend — the exact blind spot #1729 describes: a future
// regression that would otherwise pass every currently-required
// compatibility gate.
func (r Report) Fatal() bool {
	return r.Mismatch > 0
}

func run() error {
	var (
		refURL  = flag.String("ref", "", "reference backend base URL")
		cerbURL = flag.String("cerberus", "", "cerberus base URL")
		report  = flag.String("report", "", "JSON report output path")
		timeout = flag.Duration("timeout", 30*time.Second, "per-request HTTP timeout")
		end     = flag.String("end", "", "end of the seeded fixture's window, RFC 3339")
		window  = flag.Int("range", 0, "length of the seeded fixture's window, in seconds")
	)
	flag.Parse()
	if *refURL == "" || *cerbURL == "" || *report == "" || *end == "" || *window <= 0 {
		return fmt.Errorf("-ref, -cerberus, -report, -end and -range are all required")
	}
	endTime, err := time.Parse(time.RFC3339, *end)
	if err != nil {
		return fmt.Errorf("-end: %w", err)
	}
	startTime := endTime.Add(-time.Duration(*window) * time.Second)

	client := &http.Client{Timeout: *timeout}
	var rep Report
	for _, ep := range metadataEndpoints() {
		for _, sh := range matchShapes() {
			res := runCase(client, *refURL, *cerbURL, ep, sh)
			rep.Total++
			switch res.Verdict {
			case verdictParity:
				rep.Parity++
			case verdictMismatch:
				rep.Mismatch++
			default:
				rep.HardError++
			}
			rep.Cases = append(rep.Cases, res)
		}
	}
	for _, ds := range dataShapes() {
		res := runDataCase(client, *refURL, *cerbURL, ds, startTime, endTime)
		rep.Total++
		switch res.Verdict {
		case verdictParity:
			rep.Parity++
		case verdictMismatch:
			rep.Mismatch++
		default:
			rep.HardError++
		}
		rep.Cases = append(rep.Cases, res)
	}

	if err := writeReport(*report, rep); err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	fmt.Fprintf(os.Stderr,
		"==> metadata-parity: total=%d parity=%d mismatch=%d hard_error=%d -> %s\n",
		rep.Total, rep.Parity, rep.Mismatch, rep.HardError, *report)
	for _, c := range rep.Cases {
		if c.Verdict != verdictParity {
			fmt.Fprintf(os.Stderr, "    [%s] %s match[]=%q (want %d): ref=%d cerberus=%d %s\n",
				c.Verdict, c.Endpoint, c.Match, c.Expect, c.RefStatus, c.CerberusStatus, c.Detail)
		}
	}

	// A mismatch means at least one backend answered a status other
	// than the shape's expected one — the report above already landed
	// on disk so the artifact survives this branch. Only hard_error
	// (transport failure, 5xx) stays non-fatal: that's infrastructure,
	// not a parity verdict.
	if rep.Fatal() {
		return fmt.Errorf(
			"metadata-parity: %d mismatch(es) — see %s for detail; a mismatch is a real parity bug in the "+
				"match[] grammar (internal/api/prom/handler.go's parseMatchSelector) or in the answer a match[] "+
				"selects (internal/api/prom/metadata.go), never an allow-list entry",
			rep.Mismatch, *report,
		)
	}
	return nil
}

// runCase fires the endpoint+shape's request at both backends and
// classifies the status pair against the shape's expected status.
func runCase(client *http.Client, refURL, cerbURL string, ep metadataEndpoint, sh matchShape) CaseResult {
	res := CaseResult{Endpoint: ep.desc, Shape: sh.desc, Match: sh.value, Expect: sh.expect}

	params := url.Values{}
	params.Set("match[]", sh.value)

	refStatus, refBody, refErr := fetch(client, refURL, ep.path, params)
	cerbStatus, cerbBody, cerbErr := fetch(client, cerbURL, ep.path, params)
	res.RefStatus, res.CerberusStatus = refStatus, cerbStatus

	switch {
	case refErr != nil:
		res.Verdict = verdictHardError
		res.Detail = "reference fetch: " + refErr.Error()
	case cerbErr != nil:
		res.Verdict = verdictHardError
		res.Detail = "cerberus fetch: " + cerbErr.Error()
	case refStatus/100 == 5 || cerbStatus/100 == 5:
		res.Verdict = verdictHardError
		res.Detail = fmt.Sprintf("5xx: ref=%q cerberus=%q", snippet(refBody), snippet(cerbBody))
	case refStatus == sh.expect && cerbStatus == sh.expect:
		res.Verdict = verdictParity
	case refStatus != sh.expect && cerbStatus != sh.expect:
		res.Verdict = verdictMismatch
		res.Detail = fmt.Sprintf("both diverged from expected %d (ref body=%q; cerberus body=%q)",
			sh.expect, snippet(refBody), snippet(cerbBody))
	case refStatus != sh.expect:
		res.Verdict = verdictMismatch
		res.Detail = fmt.Sprintf("reference diverged from expected %d (body=%q)", sh.expect, snippet(refBody))
	default:
		res.Verdict = verdictMismatch
		res.Detail = fmt.Sprintf("cerberus diverged from expected %d (body=%q)", sh.expect, snippet(cerbBody))
	}
	return res
}

// runDataCase fires one dataShape at both backends over [start, end] and
// requires a 200 from each carrying the same `data` set.
func runDataCase(client *http.Client, refURL, cerbURL string, ds dataShape, start, end time.Time) CaseResult {
	res := CaseResult{Endpoint: ds.path, Shape: ds.desc, Match: strings.Join(ds.matchers, " "), Expect: http.StatusOK}

	params := url.Values{}
	params.Set("start", strconv.FormatInt(start.Unix(), 10))
	params.Set("end", strconv.FormatInt(end.Unix(), 10))
	for _, m := range ds.matchers {
		params.Add("match[]", m)
	}
	refStatus, refBody, refErr := fetch(client, refURL, ds.path, params)
	cerbStatus, cerbBody, cerbErr := fetch(client, cerbURL, ds.path, params)
	res.RefStatus, res.CerberusStatus = refStatus, cerbStatus

	switch {
	case refErr != nil:
		res.Verdict = verdictHardError
		res.Detail = "reference fetch: " + refErr.Error()
		return res
	case cerbErr != nil:
		res.Verdict = verdictHardError
		res.Detail = "cerberus fetch: " + cerbErr.Error()
		return res
	case refStatus/100 == 5 || cerbStatus/100 == 5:
		res.Verdict = verdictHardError
		res.Detail = fmt.Sprintf("5xx: ref=%q cerberus=%q", snippet(refBody), snippet(cerbBody))
		return res
	case refStatus != http.StatusOK || cerbStatus != http.StatusOK:
		res.Verdict = verdictMismatch
		res.Detail = fmt.Sprintf("want 200 from both (ref body=%q; cerberus body=%q)", snippet(refBody), snippet(cerbBody))
		return res
	}
	refData, refDecodeErr := sortedData(refBody)
	cerbData, cerbDecodeErr := sortedData(cerbBody)
	switch {
	case refDecodeErr != nil || cerbDecodeErr != nil:
		res.Verdict = verdictMismatch
		res.Detail = fmt.Sprintf("undecodable data: ref=%v cerberus=%v", refDecodeErr, cerbDecodeErr)
	case ds.selectsNothing:
		res.Verdict = verdictParity
		if len(refData) != 0 || len(cerbData) != 0 {
			res.Verdict = verdictMismatch
			res.Detail = fmt.Sprintf("a selector no series matches: want no data from both, ref=%q cerberus=%q", refData, cerbData)
		}
	case len(refData) == 0:
		res.Verdict = verdictMismatch
		res.Detail = "the reference selected nothing: the seeded compat_meta_* families are missing, so the case compares nothing"
	case !slices.Equal(refData, cerbData):
		res.Verdict = verdictMismatch
		res.Detail = fmt.Sprintf("ref=%q cerberus=%q", refData, cerbData)
	default:
		res.Verdict = verdictParity
	}
	return res
}

// sortedData decodes a Prometheus API body's string-array `data`, sorted.
func sortedData(body []byte) ([]string, error) {
	var env struct {
		Data []string `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, err
	}
	slices.Sort(env.Data)
	return env.Data, nil
}

func fetch(client *http.Client, base, path string, params url.Values) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), client.Timeout)
	defer cancel()

	u := strings.TrimRight(base, "/") + path + "?" + params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("read body: %w", err)
	}
	return resp.StatusCode, body, nil
}

func snippet(b []byte) string {
	const maxSnippetLen = 300
	s := strings.TrimSpace(string(b))
	if len(s) > maxSnippetLen {
		s = s[:maxSnippetLen] + "…"
	}
	return s
}

func writeReport(path string, rep Report) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	out, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o600)
}
