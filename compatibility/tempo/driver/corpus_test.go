package main

import (
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
)

func TestParseCorpus_Basic(t *testing.T) {
	t.Parallel()
	in := `# leading comment
-- name --
attr_eq
-- query --
{ resource.service.name = "checkout" }
-- endpoint --
search
-- expected_min_traces --
1
-- expected_max_traces --
200
-- expected_services --
checkout
-- name --
status_error
-- query --
{ status = error }
-- endpoint --
search
-- expected_min_traces --
0
`
	got, err := parseCorpus(strings.NewReader(in), "test")
	if err != nil {
		t.Fatalf("parseCorpus: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 cases, got %d", len(got))
	}
	if got[0].Name != "attr_eq" || got[0].Query != `{ resource.service.name = "checkout" }` {
		t.Fatalf("case[0] = %+v", got[0])
	}
	if got[0].Endpoint != "search" {
		t.Fatalf("case[0] endpoint = %q", got[0].Endpoint)
	}
	if got[0].ExpectedMinTraces != 1 || got[0].ExpectedMaxTraces != 200 {
		t.Fatalf("case[0] bounds = %d..%d", got[0].ExpectedMinTraces, got[0].ExpectedMaxTraces)
	}
	if len(got[0].ExpectedServices) != 1 || got[0].ExpectedServices[0] != "checkout" {
		t.Fatalf("case[0] services = %v", got[0].ExpectedServices)
	}
	if got[1].Name != "status_error" {
		t.Fatalf("case[1] name = %q", got[1].Name)
	}
}

func TestParseCorpus_DefaultEndpointIsSearch(t *testing.T) {
	t.Parallel()
	in := `-- name --
default_ep
-- query --
{ duration > 100ms }
`
	got, err := parseCorpus(strings.NewReader(in), "test")
	if err != nil {
		t.Fatalf("parseCorpus: %v", err)
	}
	if got[0].Endpoint != "search" {
		t.Fatalf("expected default endpoint = search, got %q", got[0].Endpoint)
	}
}

func TestParseCorpus_TracesEndpointRequiresTemplate(t *testing.T) {
	t.Parallel()
	in := `-- name --
trace_by_id
-- query --
{ }
-- endpoint --
traces
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("expected error: traces endpoint without traceid_template")
	}
}

func TestParseCorpus_TracesEndpointWithTemplateOK(t *testing.T) {
	t.Parallel()
	in := `-- name --
trace_by_id
-- query --
{ }
-- endpoint --
traces
-- traceid_template --
checkout/0
`
	got, err := parseCorpus(strings.NewReader(in), "test")
	if err != nil {
		t.Fatalf("parseCorpus: %v", err)
	}
	if got[0].TraceIDTemplate != "checkout/0" {
		t.Fatalf("traceid_template = %q", got[0].TraceIDTemplate)
	}
}

func TestParseCorpus_RootNameRECompiles(t *testing.T) {
	t.Parallel()
	in := `-- name --
re
-- query --
{ resource.service.name = "checkout" }
-- expected_root_name_re --
^GET /api/[a-z]+/[0-9]+$
`
	got, err := parseCorpus(strings.NewReader(in), "test")
	if err != nil {
		t.Fatalf("parseCorpus: %v", err)
	}
	if got[0].ExpectedRootNameRE == nil {
		t.Fatal("expected_root_name_re did not compile")
	}
	if !got[0].ExpectedRootNameRE.MatchString("GET /api/checkout/3") {
		t.Fatalf("regex did not match expected fixture root name")
	}
}

func TestParseCorpus_BadRegexFails(t *testing.T) {
	t.Parallel()
	in := `-- name --
re
-- query --
{ }
-- expected_root_name_re --
[unclosed
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("expected error on bad regex")
	}
}

func TestParseCorpus_UnknownSectionFails(t *testing.T) {
	t.Parallel()
	in := `-- name --
x
-- query --
{ }
-- bogus --
y
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("expected error on unknown section")
	}
}

// TestParseCorpus_PerCaseOptOutRejected pins the removal of the
// per-case opt-out mechanism. The parser must reject the legacy
// opt-out section as an unknown section so a corpus author can't
// reintroduce the "stub it for later" workflow that the harness
// intentionally lacks.
func TestParseCorpus_PerCaseOptOutRejected(t *testing.T) {
	t.Parallel()
	in := `-- name --
x
-- query --
{ }
-- skip_reason --
nope
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("expected error: legacy per-case opt-out is no longer a recognized section")
	}
}

func TestParseCorpus_EmptyFails(t *testing.T) {
	t.Parallel()
	if _, err := parseCorpus(strings.NewReader("# only comments\n"), "test"); err == nil {
		t.Fatal("expected error on empty corpus")
	}
}

func TestParseCorpus_ContentBeforeFirstHeaderFails(t *testing.T) {
	t.Parallel()
	in := `not a header
-- name --
x
-- query --
{ }
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("expected error on content before first header")
	}
}

func TestParseCorpus_UnknownEndpointFails(t *testing.T) {
	t.Parallel()
	in := `-- name --
x
-- query --
{ }
-- endpoint --
bogus
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("expected error on unknown endpoint")
	}
}

func TestSmokeCorpus_LoadsAndMeetsFloor(t *testing.T) {
	t.Parallel()
	cases, err := LoadCorpus(filepath.Join("corpus", "smoke.txtar"))
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	if len(cases) < 20 {
		t.Fatalf("smoke corpus shrunk: got %d, want >= 20", len(cases))
	}
	// Every case has a non-empty query unless the endpoint is one
	// of the "no TraceQL" kinds (search_recent + the four tag endpoints).
	for _, c := range cases {
		if c.Query == "" && c.Endpoint != "search_recent" && !isTagEndpoint(c.Endpoint) {
			t.Fatalf("case %q: empty query but endpoint=%q", c.Name, c.Endpoint)
		}
	}
}

func TestSmokeCorpus_TagEndpointCoverage(t *testing.T) {
	t.Parallel()
	cases, err := LoadCorpus(filepath.Join("corpus", "smoke.txtar"))
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	// PR 6 commits the four tag endpoints. Every endpoint kind must
	// have at least one case in the smoke corpus so the differ
	// exercises the full response-shape matrix on every nightly run.
	required := map[string]bool{
		"tags_v1":       false,
		"tags_v2":       false,
		"tag_values_v1": false,
		"tag_values_v2": false,
	}
	for _, c := range cases {
		if _, ok := required[c.Endpoint]; ok {
			required[c.Endpoint] = true
		}
	}
	for ep, seen := range required {
		if !seen {
			t.Errorf("smoke corpus lacks a case for endpoint=%q", ep)
		}
	}
}

func TestParseCorpus_TagValuesRequiresTagName(t *testing.T) {
	t.Parallel()
	for _, ep := range []string{"tag_values_v1", "tag_values_v2"} {
		in := `-- name --
x
-- endpoint --
` + ep + `
`
		if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
			t.Fatalf("endpoint=%s without tag_name should fail", ep)
		}
	}
}

func TestParseCorpus_TagValuesWithTagNameOK(t *testing.T) {
	t.Parallel()
	in := `-- name --
tv
-- endpoint --
tag_values_v1
-- tag_name --
service.name
-- expected_values --
checkout
payments
`
	got, err := parseCorpus(strings.NewReader(in), "test")
	if err != nil {
		t.Fatalf("parseCorpus: %v", err)
	}
	if got[0].TagName != "service.name" {
		t.Fatalf("tag_name = %q", got[0].TagName)
	}
	if len(got[0].ExpectedValues) != 2 ||
		got[0].ExpectedValues[0] != "checkout" || got[0].ExpectedValues[1] != "payments" {
		t.Fatalf("expected_values = %v", got[0].ExpectedValues)
	}
}

func TestParseCorpus_TagsV2WithScopeOK(t *testing.T) {
	t.Parallel()
	in := `-- name --
tg
-- endpoint --
tags_v2
-- scope --
resource
-- expected_scopes --
resource
-- expected_min_values --
1
-- expected_max_values --
500
`
	got, err := parseCorpus(strings.NewReader(in), "test")
	if err != nil {
		t.Fatalf("parseCorpus: %v", err)
	}
	if got[0].Scope != "resource" {
		t.Fatalf("scope = %q", got[0].Scope)
	}
	if len(got[0].ExpectedScopes) != 1 || got[0].ExpectedScopes[0] != "resource" {
		t.Fatalf("expected_scopes = %v", got[0].ExpectedScopes)
	}
	if got[0].ExpectedMinValues != 1 || got[0].ExpectedMaxValues != 500 {
		t.Fatalf("min/max values = %d..%d", got[0].ExpectedMinValues, got[0].ExpectedMaxValues)
	}
}

func TestParseCorpus_ScopeOnlyValidForTagsV2(t *testing.T) {
	t.Parallel()
	in := `-- name --
bad
-- query --
{ x = 1 }
-- endpoint --
search
-- scope --
resource
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("scope on a non-tags_v2 case should fail")
	}
}

func TestParseCorpus_MetricsRangeSections(t *testing.T) {
	t.Parallel()
	in := `-- name --
metrics_rate
-- query --
{ } | rate()
-- endpoint --
metrics_range
-- step --
60s
-- expected_min_series --
1
-- expected_max_series --
10
-- expected_samples_per_series --
5
-- semantic_checks --
samples_non_negative
groupby_labels_present:resource.service.name
`
	got, err := parseCorpus(strings.NewReader(in), "test")
	if err != nil {
		t.Fatalf("parseCorpus: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 case, got %d", len(got))
	}
	c := got[0]
	if c.Endpoint != "metrics_range" {
		t.Fatalf("Endpoint = %q", c.Endpoint)
	}
	if c.Step != "60s" {
		t.Fatalf("Step = %q", c.Step)
	}
	if c.ExpectedMinSeries != 1 || c.ExpectedMaxSeries != 10 {
		t.Fatalf("series bounds = %d..%d", c.ExpectedMinSeries, c.ExpectedMaxSeries)
	}
	if c.ExpectedSamplesPerSeries != 5 {
		t.Fatalf("ExpectedSamplesPerSeries = %d", c.ExpectedSamplesPerSeries)
	}
	if len(c.SemanticChecks) != 2 {
		t.Fatalf("SemanticChecks = %v", c.SemanticChecks)
	}
	if c.SemanticChecks[0] != "samples_non_negative" {
		t.Fatalf("SemanticChecks[0] = %q", c.SemanticChecks[0])
	}
	if c.SemanticChecks[1] != "groupby_labels_present:resource.service.name" {
		t.Fatalf("SemanticChecks[1] = %q", c.SemanticChecks[1])
	}
}

func TestParseCorpus_MetricsRangeRequiresStep(t *testing.T) {
	t.Parallel()
	in := `-- name --
no_step
-- query --
{ } | rate()
-- endpoint --
metrics_range
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("expected error: metrics_range without step")
	}
}

func TestParseCorpus_MetricsInstantOK(t *testing.T) {
	t.Parallel()
	in := `-- name --
instant
-- query --
{ } | rate()
-- endpoint --
metrics_instant
`
	got, err := parseCorpus(strings.NewReader(in), "test")
	if err != nil {
		t.Fatalf("parseCorpus: %v", err)
	}
	if got[0].Endpoint != "metrics_instant" {
		t.Fatalf("Endpoint = %q", got[0].Endpoint)
	}
}

func TestParseCorpus_ExpectStatusOK(t *testing.T) {
	t.Parallel()
	in := `-- name --
bad_scope
-- endpoint --
tags_v2
-- scope --
all
-- expect_status --
400
`
	got, err := parseCorpus(strings.NewReader(in), "test")
	if err != nil {
		t.Fatalf("parseCorpus: %v", err)
	}
	if got[0].ExpectedStatus != 400 {
		t.Fatalf("ExpectedStatus = %d, want 400", got[0].ExpectedStatus)
	}
}

func TestParseCorpus_ExpectStatusRejects2xx(t *testing.T) {
	t.Parallel()
	in := `-- name --
bad
-- query --
{ x = 1 }
-- endpoint --
search
-- expect_status --
200
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("expect_status outside 4xx/5xx should fail — that's what the ordinary body-diff path is for")
	}
}

func TestParseCorpus_ExpectStatusRejectsTracesEndpoint(t *testing.T) {
	t.Parallel()
	in := `-- name --
bad
-- endpoint --
traces
-- traceid_template --
svc/0
-- expect_status --
404
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("expect_status on endpoint=traces should fail — that endpoint runs through the proto differ, which this axis does not cover")
	}
}

func TestParseCorpus_ExpectStatusRejectsBodyAssertionCombo(t *testing.T) {
	t.Parallel()
	in := `-- name --
bad
-- query --
{ x = 1 }
-- endpoint --
search
-- expect_status --
400
-- expected_min_traces --
1
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("expect_status combined with a body-shape assertion should fail — the status-parity path never parses the body, so expected_min_traces would silently never run")
	}
}

func TestParseCorpus_ExpectGRPCCodeByName(t *testing.T) {
	t.Parallel()
	in := `-- name --
bad_scope
-- endpoint --
tags_v2
-- scope --
all
-- expect_grpc_code --
InvalidArgument
`
	got, err := parseCorpus(strings.NewReader(in), "test")
	if err != nil {
		t.Fatalf("parseCorpus: %v", err)
	}
	if got[0].ExpectedGRPCCode != codes.InvalidArgument {
		t.Fatalf("ExpectedGRPCCode = %s, want InvalidArgument", got[0].ExpectedGRPCCode)
	}
}

func TestParseCorpus_ExpectGRPCCodeByInt(t *testing.T) {
	t.Parallel()
	in := `-- name --
bad_scope
-- endpoint --
tags_v2
-- scope --
all
-- expect_grpc_code --
3
`
	got, err := parseCorpus(strings.NewReader(in), "test")
	if err != nil {
		t.Fatalf("parseCorpus: %v", err)
	}
	if got[0].ExpectedGRPCCode != codes.InvalidArgument {
		t.Fatalf("ExpectedGRPCCode = %s, want InvalidArgument (int form)", got[0].ExpectedGRPCCode)
	}
}

func TestParseCorpus_ExpectGRPCCodeRejectsOK(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"OK", "0"} {
		t.Run(body, func(t *testing.T) {
			t.Parallel()
			in := `-- name --
bad
-- query --
{ x = 1 }
-- endpoint --
search
-- expect_grpc_code --
` + body + "\n"
			if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
				t.Fatal("expect_grpc_code OK should fail — this axis exists to express rejection parity, not success parity")
			}
		})
	}
}

func TestParseCorpus_ExpectGRPCCodeRejectsUnrecognisedName(t *testing.T) {
	t.Parallel()
	in := `-- name --
bad
-- query --
{ x = 1 }
-- endpoint --
search
-- expect_grpc_code --
NotACode
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("expect_grpc_code with an unrecognised name should fail")
	}
}

func TestParseCorpus_ExpectGRPCCodeRejectsOutOfRangeInt(t *testing.T) {
	t.Parallel()
	in := `-- name --
bad
-- query --
{ x = 1 }
-- endpoint --
search
-- expect_grpc_code --
999
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("expect_grpc_code with an out-of-range int should fail")
	}
}

func TestParseCorpus_ExpectGRPCCodeRejectsEndpointWithNoRPC(t *testing.T) {
	t.Parallel()
	in := `-- name --
bad
-- endpoint --
traces
-- traceid_template --
svc/0
-- expect_grpc_code --
InvalidArgument
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("expect_grpc_code on endpoint=traces should fail — no StreamingQuerier RPC exists for it")
	}
}

func TestParseCorpus_ExpectGRPCCodeRejectsBodyAssertionCombo(t *testing.T) {
	t.Parallel()
	in := `-- name --
bad
-- query --
{ x = 1 }
-- endpoint --
search
-- expect_grpc_code --
InvalidArgument
-- expected_min_traces --
1
`
	if _, err := parseCorpus(strings.NewReader(in), "test"); err == nil {
		t.Fatal("expect_grpc_code combined with a body-shape assertion should fail — the gRPC status-parity path never parses the body")
	}
}

// TestParseCorpus_ExpectGRPCCodeIndependentOfExpectStatus pins the
// sibling relationship (#1714): a case may carry expect_grpc_code
// without expect_status (HTTP-transport runs the ordinary body-diff
// path; only the gRPC transport treats this case as a rejection).
func TestParseCorpus_ExpectGRPCCodeIndependentOfExpectStatus(t *testing.T) {
	t.Parallel()
	in := `-- name --
bad_scope
-- endpoint --
tags_v2
-- scope --
all
-- expect_grpc_code --
InvalidArgument
`
	got, err := parseCorpus(strings.NewReader(in), "test")
	if err != nil {
		t.Fatalf("parseCorpus: %v", err)
	}
	if got[0].ExpectedStatus != 0 {
		t.Fatalf("ExpectedStatus = %d, want 0 (unset)", got[0].ExpectedStatus)
	}
	if got[0].ExpectedGRPCCode != codes.InvalidArgument {
		t.Fatalf("ExpectedGRPCCode = %s, want InvalidArgument", got[0].ExpectedGRPCCode)
	}
}

// TestParseCorpus_TagsQueryGuards pins the guards that keep a `q`-sending
// tag case honest, on both sides of the V1/V2 asymmetry. V2 narrows, so a
// V2 case must name a key the narrowing drops — otherwise it passes
// identically against a backend that ignores the parameter, the very bug
// it exists to catch. V1 does not narrow, so a V1 case must name a key
// the narrowing WOULD have dropped, and may not claim any key is absent:
// that claim is the false premise this pair of routes was once written
// on, and it failed against reference Tempo.
func TestParseCorpus_TagsQueryGuards(t *testing.T) {
	t.Parallel()
	for name, src := range map[string]string{
		"v2 query without absent values": `-- name --
q_no_absent
-- endpoint --
tags_v2
-- query --
{ span.http.method = "GET" }
-- expected_values --
http.method
`,
		"v1 query with absent values": `-- name --
q_v1_absent
-- endpoint --
tags_v1
-- query --
{ span.http.method = "GET" }
-- expected_values --
http.method
-- expected_absent_values --
child.index
`,
		"v1 query without expected values": `-- name --
q_v1_bare
-- endpoint --
tags_v1
-- query --
{ span.http.method = "GET" }
`,
		"absent values on a non-tags endpoint": `-- name --
absent_on_search
-- endpoint --
search
-- query --
{ span.http.method = "GET" }
-- expected_absent_values --
child.index
`,
		// The same four guards on the tag-VALUES pair (#1932). They are
		// stated over the endpoint's `q` contract, not over endpoint
		// names, so the value routes inherit them rather than being a
		// second place the rules could rot.
		"tag values v2 query without absent values": `-- name --
q_values_no_absent
-- endpoint --
tag_values_v2
-- tag_name --
.service.name
-- query --
{ resource.service.name = "checkout" }
-- expected_values --
checkout
`,
		"tag values v1 query with absent values": `-- name --
q_values_v1_absent
-- endpoint --
tag_values_v1
-- tag_name --
service.name
-- query --
{ resource.service.name = "checkout" }
-- expected_values --
checkout
-- expected_absent_values --
payments
`,
		"tag values v1 query without expected values": `-- name --
q_values_v1_bare
-- endpoint --
tag_values_v1
-- tag_name --
service.name
-- query --
{ resource.service.name = "checkout" }
`,
		"absent values on a metrics endpoint": `-- name --
absent_on_metrics
-- endpoint --
metrics_instant
-- query --
{ span.http.method = "GET" } | rate()
-- expected_absent_values --
child.index
`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := parseCorpus(strings.NewReader(src), "t.txtar"); err == nil {
				t.Fatal("want a parse error, got nil")
			}
		})
	}
}

// TestParseCorpus_TagsQueryStatusParity pins that a status-parity case on a
// narrowing tag route loads without the body assertions a body case needs:
// it parses no body, and may carry none.
func TestParseCorpus_TagsQueryStatusParity(t *testing.T) {
	t.Parallel()
	const src = `-- name --
q_values_status
-- endpoint --
tag_values_v2
-- tag_name --
.child.index
-- query --
{ span.a = "0" || span.a = "1" }
-- expect_status --
500
-- expect_grpc_code --
Internal
`
	cases, err := parseCorpus(strings.NewReader(src), "t.txtar")
	if err != nil {
		t.Fatalf("parseCorpus: %v", err)
	}
	if len(cases) != 1 || cases[0].ExpectedStatus != http.StatusInternalServerError || cases[0].ExpectedGRPCCode != codes.Internal {
		t.Fatalf("cases = %+v, want one case expecting 500 and Internal", cases)
	}
}

// TestParseCorpus_TagsQueryShapes is the positive control for the guards
// above: the two shapes the corpus actually uses parse, and every half
// lands on the case.
func TestParseCorpus_TagsQueryShapes(t *testing.T) {
	t.Parallel()
	const v2Src = `-- name --
q_scoped_v2
-- endpoint --
tags_v2
-- query --
{ span.http.method = "GET" }
-- expected_values --
http.method
-- expected_absent_values --
child.index
`
	const v1Src = `-- name --
q_ignored_v1
-- endpoint --
tags_v1
-- query --
{ span.http.method = "GET" }
-- expected_values --
http.method
child.index
`
	v2, err := parseCorpus(strings.NewReader(v2Src), "t.txtar")
	if err != nil {
		t.Fatalf("parseCorpus v2: %v", err)
	}
	if len(v2) != 1 {
		t.Fatalf("v2 case count: want 1, got %d", len(v2))
	}
	if v2[0].Query != `{ span.http.method = "GET" }` {
		t.Errorf("v2 query = %q", v2[0].Query)
	}
	if len(v2[0].ExpectedAbsentValues) != 1 || v2[0].ExpectedAbsentValues[0] != "child.index" {
		t.Errorf("v2 expected_absent_values = %v", v2[0].ExpectedAbsentValues)
	}

	v1, err := parseCorpus(strings.NewReader(v1Src), "t.txtar")
	if err != nil {
		t.Fatalf("parseCorpus v1: %v", err)
	}
	if len(v1) != 1 {
		t.Fatalf("v1 case count: want 1, got %d", len(v1))
	}
	if len(v1[0].ExpectedAbsentValues) != 0 {
		t.Errorf("v1 expected_absent_values = %v", v1[0].ExpectedAbsentValues)
	}
	if !slices.Contains(v1[0].ExpectedValues, "child.index") {
		t.Errorf("v1 expected_values = %v", v1[0].ExpectedValues)
	}
}

func TestParseCorpus_V2UnextractableTagQueriesAssertUnfilteredAnswers(t *testing.T) {
	t.Parallel()

	for name, src := range map[string]string{
		"tag names": `-- name --
malformed_tags
-- endpoint --
tags_v2
-- query --
{{{
-- expected_values --
child.index
`,
		"tag values": `-- name --
malformed_values
-- endpoint --
tag_values_v2
-- tag_name --
.service.name
-- query --
{{{
-- expected_values --
payments
`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := parseCorpus(strings.NewReader(src), "t.txtar"); err != nil {
				t.Fatalf("parseCorpus: %v", err)
			}
		})
	}
}

// TestParseCorpus_TagValuesQueryShapes is the positive control on the
// tag-VALUES pair: the two shapes the corpus uses parse, and the
// strict-subset assertion the loader used to refuse outright on these
// endpoints now lands on the case (#1932).
//
// That refusal is why the missing filter went unnoticed for as long as
// it did — the value routes ignored `q` entirely, and the one assertion
// that could have said so was a parse error, so no corpus case could
// have been written to fail.
func TestParseCorpus_TagValuesQueryShapes(t *testing.T) {
	t.Parallel()
	const v2Src = `-- name --
q_scoped_values_v2
-- endpoint --
tag_values_v2
-- tag_name --
.service.name
-- query --
{ resource.service.name = "checkout" }
-- expected_values --
checkout
-- expected_absent_values --
payments
`
	const v1Src = `-- name --
q_ignored_values_v1
-- endpoint --
tag_values_v1
-- tag_name --
service.name
-- query --
{ resource.service.name = "checkout" }
-- expected_values --
checkout
payments
`
	v2, err := parseCorpus(strings.NewReader(v2Src), "t.txtar")
	if err != nil {
		t.Fatalf("parseCorpus v2: %v", err)
	}
	if len(v2) != 1 {
		t.Fatalf("v2 case count: want 1, got %d", len(v2))
	}
	if v2[0].Query != `{ resource.service.name = "checkout" }` {
		t.Errorf("v2 query = %q", v2[0].Query)
	}
	if len(v2[0].ExpectedAbsentValues) != 1 || v2[0].ExpectedAbsentValues[0] != "payments" {
		t.Errorf("v2 expected_absent_values = %v", v2[0].ExpectedAbsentValues)
	}

	v1, err := parseCorpus(strings.NewReader(v1Src), "t.txtar")
	if err != nil {
		t.Fatalf("parseCorpus v1: %v", err)
	}
	if len(v1) != 1 {
		t.Fatalf("v1 case count: want 1, got %d", len(v1))
	}
	if len(v1[0].ExpectedAbsentValues) != 0 {
		t.Errorf("v1 expected_absent_values = %v", v1[0].ExpectedAbsentValues)
	}
	if !slices.Contains(v1[0].ExpectedValues, "payments") {
		t.Errorf("v1 expected_values = %v", v1[0].ExpectedValues)
	}
}
