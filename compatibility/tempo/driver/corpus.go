// Corpus loader for the Tempo / TraceQL compatibility differ.
//
// The format is a lightweight TXTAR variant — the parser looks at
// single-line `-- section --` headers and treats every non-header
// line as section body. The supported sections:
//
//	-- name --                  short identifier, used in the report
//	-- query --                 the TraceQL expression (search / metrics
//	                            endpoints). On all four tag-discovery
//	                            endpoints it is optional and rides as the `q`
//	                            narrowing parameter, which restricts the
//	                            answer to the keys (tags_*) or values
//	                            (tag_values_*) the selected spans carry.
//	                            Only the V2 routes honour it — see
//	                            validateTagAssertions.
//	-- endpoint --              one of: search | search_recent | traces |
//	                            traces_v2 | tags_v1 | tags_v2 |
//	                            tag_values_v1 | tag_values_v2 |
//	                            metrics_range | metrics_instant
//	-- traceid_template --      a template like "{svc}/{idx}" (only for
//	                            `traces` / `traces_v2`)
//	-- tag_name --              attribute key whose values to enumerate
//	                            (tag_values_v1 / tag_values_v2 only)
//	-- scope --                 optional `?scope=` filter for tags_v2. The
//	                            accepted set is upstream Tempo's:
//	                            none | trace | span | resource | event | link |
//	                            instrumentation (traceql.AttributeScopeFromString)
//	                            plus intrinsic (api.ParseSearchTagsRequest's
//	                            carve-out). Empty omits the parameter, so both
//	                            backends return the unfiltered scope set.
//	                            Anything outside that set — `all` included — is a
//	                            400 on both backends and belongs in an
//	                            `-- expect_status --` case.
//	-- step --                  step duration (e.g. "60s") — only for metrics_range
//	-- spss --                  integer; sent as the `spss` (spans-per-spanset)
//	                            URL param on search cases AND switches on the
//	                            differ's spanSets comparison for the case (an
//	                            explicit spss makes the capped-set semantics
//	                            well-defined on both backends)
//	-- expected_min_traces --   integer; minimum traces both sides must return
//	-- expected_max_traces --   integer; maximum traces either side may return
//	-- expected_min_values --   integer; minimum list cardinality for tag /
//	                            tag-values endpoints
//	-- expected_max_values --   integer; maximum list cardinality for tag /
//	                            tag-values endpoints
//	-- expected_values --       newline-separated subset that must appear in
//	                            the response list (tag-names or tag-values)
//	-- expected_absent_values --newline-separated set that must NOT appear in
//	                            the tag-names / tag-values list — the
//	                            strict-subset half of a `q`-scoped tags_v2 or
//	                            tag_values_v2 case (the V1 routes ignore `q`,
//	                            so a V1 case asserts the wide answer instead)
//	-- expected_scopes --       newline-separated subset of scope names
//	                            (resource / span / intrinsic) that must
//	                            appear in tags_v2 responses
//	-- expected_services --     newline-separated list of `service.name` values
//	                            that should appear in `rootServiceName`
//	-- expected_root_name_re -- Go regexp; every returned trace's rootTraceName
//	                            must match
//	-- expected_min_series --   integer; minimum metrics series both sides must
//	                            return (metrics endpoints only)
//	-- expected_max_series --   integer; maximum metrics series either side may
//	                            return (metrics endpoints only)
//	-- expected_samples_per_series --   integer; minimum samples per series
//	                            (metrics endpoints only)
//	-- semantic_checks --       newline-separated list of semantic-consistency
//	                            check names; each check runs per-backend against
//	                            the parsed response (see differ.go::SemanticChecks
//	                            for the registered names)
//	-- expect_status --         a 4xx/5xx HTTP status code both backends must
//	                            return for this case (status-parity axis — see
//	                            diff.go::diffStatusParityCase). Mutually
//	                            exclusive with every expected_* body assertion
//	                            and with semantic_checks (the body is never
//	                            parsed for a status-parity case, so any of
//	                            those would silently never run) and with
//	                            endpoint=traces / traces_v2 (those two run
//	                            through the proto-aware differ in
//	                            proto_fetch.go, which this axis does not cover).
//	-- expect_grpc_code --      the gRPC-transport SIBLING of expect_status
//	                            (#1714) — a google.golang.org/grpc/codes.Code
//	                            both backends' StreamingQuerier RPC must fail
//	                            with (status-parity axis — see
//	                            grpc_diff.go::diffStatusParityCaseGRPC). Named
//	                            either by the code's canonical String() form
//	                            (e.g. "InvalidArgument") or its small integer
//	                            value (e.g. "3"); "OK"/"0" is rejected — this
//	                            axis exists for rejection parity, and the
//	                            ordinary body-diff path already covers success.
//	                            Independent of expect_status: HTTP status ints
//	                            and gRPC codes are different domains with no
//	                            canonical mapping between them, so a case
//	                            wanting rejection-parity coverage on both
//	                            transports sets both fields explicitly rather
//	                            than one being derived from the other. Same
//	                            mutual-exclusion rules as expect_status
//	                            (no body-shape assertion), plus it is only
//	                            valid on an endpoint grpcSupportsEndpoint
//	                            recognizes (grpc_diff.go) — there is no RPC to
//	                            fail on the others.
//
// There is intentionally no opt-out marker on a per-case basis: a case
// that can't run is removed from the corpus, not flagged. Keeping the
// corpus a strict declaration of "this must diff cleanly" eliminates the
// "stub it for later" failure mode where a future contributor forgets to
// turn the case back on once the missing functionality lands.
//
// Cases are separated by the next `-- name --` header. Lines starting
// with `#` outside section bodies are comments. Inside a section body,
// `#`-prefixed lines are also stripped before the body is interpreted
// so a corpus author can group related cases with header comments
// between them without the trailing case's last section accidentally
// swallowing the comment.
//
// The section-header machinery is trivially small (~80 lines) so
// owning a TraceQL-specific loader is cheaper than carving a
// generic core.
// If we ever need a third copy, factor a small `txtar.Parser` then.

package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"
)

// endpointX are CorpusCase.Endpoint's full vocabulary — see the field's own
// doc comment below for what each one hits. Named once so every producer
// (corpus.go's own parser/validator) and consumer (differ.go,
// differ_metrics.go, diff.go, grpc_diff.go) agree on the exact string.
const (
	endpointSearch         = "search"
	endpointSearchRecent   = "search_recent"
	endpointTraces         = "traces"
	endpointTracesV2       = "traces_v2"
	endpointTagsV1         = "tags_v1"
	endpointTagsV2         = "tags_v2"
	endpointTagValuesV1    = "tag_values_v1"
	endpointTagValuesV2    = "tag_values_v2"
	endpointMetricsRange   = "metrics_range"
	endpointMetricsInstant = "metrics_instant"
)

// CorpusCase is one entry parsed out of the TXTAR file.
//
// Every field except Name + Query + Endpoint is optional; the differ
// applies whichever assertions are populated and ignores the rest. That
// keeps the corpus author free to add narrow per-case assertions without
// having to populate the whole schema.
type CorpusCase struct {
	// Name is a short identifier surfaced in the markdown report.
	Name string

	// Query is the raw TraceQL expression. It is sent to both backends
	// verbatim (URL-encoded by the differ) so a deliberate parser-only
	// query (no result expected) round-trips through the same code path
	// as a normal corpus case.
	Query string

	// Endpoint selects the HTTP path the differ hits:
	//
	//   * search           GET /api/search?q=<TraceQL>
	//   * search_recent    GET /api/search/recent (TraceQL ignored)
	//   * traces           GET /api/traces/<id>    (TraceIDTemplate populated)
	//   * traces_v2        GET /api/v2/traces/<id> (TraceIDTemplate populated;
	//                      body is the tempopb.TraceByIDResponse envelope,
	//                      not the bare v1 trace — see proto_fetch.go)
	//   * tags_v1          GET /api/search/tags
	//   * tags_v2          GET /api/v2/search/tags[?scope=<Scope>]
	//   * tag_values_v1    GET /api/search/tag/{TagName}/values
	//   * tag_values_v2    GET /api/v2/search/tag/{TagName}/values
	//   * metrics_range    GET /api/metrics/query_range (Step populated)
	//   * metrics_instant  GET /api/metrics/query
	//
	// The seeder pushes data with deterministic trace IDs derived from
	// (service, traceIdx); see TraceIDTemplate below for the format.
	Endpoint string

	// TraceIDTemplate is only consulted when Endpoint is endpointTraces or
	// endpointTracesV2.
	// Format: "<svc>/<idx>" — the differ derives the byte-identical
	// 16-byte trace ID via the same hash the seeder uses, hex-encodes
	// it, and substitutes it into the URL. Decoupling the template
	// from the binary trace ID keeps the corpus file human-editable.
	TraceIDTemplate string

	// TagName is the {name} path component for the tag_values_v1 /
	// tag_values_v2 endpoints. Required for those two endpoints, unused
	// elsewhere.
	TagName string

	// Scope is the optional `?scope=` query parameter for tags_v2. One of
	// upstream Tempo's scope keywords — "none" / "trace" / "span" /
	// "resource" / "event" / "link" / "instrumentation" / "intrinsic".
	// Empty leaves the parameter off the URL (Tempo defaults to returning
	// every scope).
	Scope string

	// Step is only consulted when Endpoint == endpointMetricsRange. The string
	// is sent verbatim as the URL's `step` parameter (Tempo accepts
	// "60s", "1m", or plain seconds). An empty Step on a metrics_range
	// case is a validation error.
	Step string

	// Spss, when > 0, is sent as the `spss` (spans-per-spanset) URL
	// param on search cases and switches on the differ's per-trace
	// spanSets comparison (see differ.go::compareSpanSets). Zero leaves
	// the param off and the spanSets fields uncompared. Only valid for
	// endpoint=search.
	Spss int

	// ExpectedMinTraces / ExpectedMaxTraces bound the cardinality both
	// backends must agree with. Zero (the default) disables the bound.
	ExpectedMinTraces int
	ExpectedMaxTraces int

	// ExpectedMinValues / ExpectedMaxValues bound the list-cardinality
	// of the tag / tag-values endpoints. Zero disables.
	ExpectedMinValues int
	ExpectedMaxValues int

	// ExpectedValues is a subset-must-be-present assertion for the
	// tag-names list (tags_v1 / tags_v2 flattened) or the tag-values list
	// (tag_values_v1 / tag_values_v2). Empty disables.
	ExpectedValues []string

	// ExpectedAbsentValues is the mirror of ExpectedValues: every entry
	// must be MISSING from the tag-names or tag-values list. It exists so
	// a `q`-scoped tags_v2 / tag_values_v2 case can assert the scoped set
	// is a STRICT subset of the unscoped one — an expected_values-only
	// case passes just as well when `q` is ignored entirely, because the
	// entries it names are in the unfiltered answer too. A V1 case never
	// carries one: V1 has no `q` to honour, so its scoped answer IS the
	// unscoped one and the assertion that catches a regression there is
	// the presence of the entries a narrowing route would have dropped.
	// Empty disables.
	ExpectedAbsentValues []string

	// ExpectedScopes is a subset-must-be-present assertion for the
	// tags_v2 response (the `Scopes[*].Name` strings). Empty disables.
	ExpectedScopes []string

	// ExpectedServices is a set membership assertion: every value listed
	// here must appear in at least one returned trace's rootServiceName.
	// Empty disables the assertion.
	ExpectedServices []string

	// ExpectedRootNameRE is a compiled regexp; if non-nil every returned
	// trace's rootTraceName must match. Compiled at parse time so the
	// differ runs without per-case regex cost.
	ExpectedRootNameRE *regexp.Regexp

	// ExpectedMinSeries / ExpectedMaxSeries bound the per-backend metrics
	// cardinality. Zero (the default) disables the bound. Applies to
	// metrics_range + metrics_instant endpoints only.
	ExpectedMinSeries int
	ExpectedMaxSeries int

	// ExpectedSamplesPerSeries is the minimum samples per series for
	// metrics_range cases. Zero disables the assertion. (Instant
	// responses don't carry a samples array — they have a single value
	// per series — so this is ignored for metrics_instant.)
	ExpectedSamplesPerSeries int

	// SemanticChecks is the list of per-backend semantic-consistency
	// check names. Each name is looked up in differ.go::SemanticChecks
	// at run time; an unknown name surfaces as an assertion reason so
	// a corpus author who mistypes a check learns from the report rather
	// than silently passing.
	//
	// A check may carry a colon-separated argument, e.g.
	// "groupby_labels_present:resource.service.name" — the parser stores
	// the raw "name:arg" string and the check function splits.
	SemanticChecks []string

	// ExpectedStatus, when non-zero, switches the case onto the
	// status-parity axis (diff.go::diffStatusParityCase): the differ
	// asserts BOTH backends respond with exactly this status code
	// instead of requiring 2xx + running the body diff. This is what
	// lets the corpus express "both backends must REJECT this input" —
	// before this field, any non-2xx response from either side was
	// folded into an opaque HardError, so a rejection-parity case could
	// never be told apart from a genuine transport failure (see
	// diff.go's package doc). Zero (the default) means "no expectation
	// beyond both sides answering the usual way" and leaves the
	// pre-existing 2xx-required behaviour untouched.
	ExpectedStatus int

	// ExpectedGRPCCode, when non-OK (the zero value, and the default),
	// switches the case onto the gRPC transport's status-parity axis
	// (grpc_diff.go::diffStatusParityCaseGRPC): the differ asserts BOTH
	// backends' StreamingQuerier RPC fails with exactly this
	// google.golang.org/grpc/codes.Code instead of requiring a clean
	// response + running the body diff. This is the gRPC-transport
	// SIBLING of ExpectedStatus (#1714), not a replacement for it — HTTP
	// status ints and gRPC codes are different domains with no canonical
	// 1:1 mapping, so a case wanting rejection-parity coverage on both
	// transports sets BOTH fields independently. A case that sets only
	// ExpectedStatus is HTTP-transport-only and is excluded from the
	// tempo-grpc score (grpc_diff.go's skippedStatusParity accounting,
	// documented in its report); one that sets only ExpectedGRPCCode
	// runs the ordinary 2xx-required body-diff path on HTTP and the
	// status-parity path on gRPC. parseGRPCCode (corpus.go) refuses to
	// ever parse codes.OK, so the zero value is unambiguous: it can only
	// mean "section absent," never "explicitly expects success."
	ExpectedGRPCCode codes.Code
}

// LoadCorpus opens a corpus file and parses it into CorpusCases.
// Errors carry the source path + line number for the failing entry so a
// hand-edit typo in the TXTAR shows up with actionable context.
func LoadCorpus(path string) ([]CorpusCase, error) {
	f, err := os.Open(path) //nolint:gosec // G304: corpus path is a trusted CLI argument
	if err != nil {
		return nil, fmt.Errorf("open corpus %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	return parseCorpus(f, path)
}

// Section keywords recognized by the corpus parser. Kept as package-level
// constants so the parser + the header-validation helpers share a single
// source of truth and so unit tests can name them directly.
const (
	secName             = "name"
	secQuery            = "query"
	secEndpoint         = "endpoint"
	secTraceIDTemplate  = "traceid_template"
	secTagName          = "tag_name"
	secScope            = "scope"
	secStep             = "step"
	secSpss             = "spss"
	secMinTraces        = "expected_min_traces"
	secMaxTraces        = "expected_max_traces"
	secMinValues        = "expected_min_values"
	secMaxValues        = "expected_max_values"
	secValues           = "expected_values"
	secAbsentValues     = "expected_absent_values"
	secScopes           = "expected_scopes"
	secServices         = "expected_services"
	secRootNameRE       = "expected_root_name_re"
	secMinSeries        = "expected_min_series"
	secMaxSeries        = "expected_max_series"
	secSamplesPerSeries = "expected_samples_per_series"
	secSemanticChecks   = "semantic_checks"
	secExpectStatus     = "expect_status"
	secExpectGRPCCode   = "expect_grpc_code"
)

// stripCommentLines returns the body with comment-only lines (`# ...`
// after trimming) removed. Comment lines between two cases are
// expected to be ignored (the corpus author wants to group related
// cases with a header comment) but they end up inside the previous
// case's last section body because the section closes only on the
// next `-- name --`. The same trick lets a section body legitimately
// contain a query that includes `#` — at the start of a line — though
// no current case does.
func stripCommentLines(raw string) string {
	var bodyLines []string
	for line := range strings.SplitSeq(raw, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		bodyLines = append(bodyLines, line)
	}
	return strings.TrimSpace(strings.Join(bodyLines, "\n"))
}

// applySection routes a flushed section body to the right field on
// `cur`. The integer / regexp parsers wrap their errors with the
// section name so the caller can prefix source:line.
func applySection(cur *CorpusCase, section, body string) error {
	switch section {
	case secName:
		cur.Name = body
	case secQuery:
		cur.Query = body
	case secEndpoint:
		cur.Endpoint = body
	case secTraceIDTemplate:
		cur.TraceIDTemplate = body
	case secTagName:
		cur.TagName = body
	case secScope:
		cur.Scope = body
	case secStep:
		cur.Step = body
	case secSpss:
		return applyIntSection(body, "spss", &cur.Spss)
	case secMinTraces:
		return applyIntSection(body, "expected_min_traces", &cur.ExpectedMinTraces)
	case secMaxTraces:
		return applyIntSection(body, "expected_max_traces", &cur.ExpectedMaxTraces)
	case secMinValues:
		return applyIntSection(body, "expected_min_values", &cur.ExpectedMinValues)
	case secMaxValues:
		return applyIntSection(body, "expected_max_values", &cur.ExpectedMaxValues)
	case secValues:
		appendNonEmptyLines(body, &cur.ExpectedValues)
	case secAbsentValues:
		appendNonEmptyLines(body, &cur.ExpectedAbsentValues)
	case secScopes:
		appendNonEmptyLines(body, &cur.ExpectedScopes)
	case secServices:
		appendNonEmptyLines(body, &cur.ExpectedServices)
	case secRootNameRE:
		if body == "" {
			return nil
		}
		re, err := regexp.Compile(body)
		if err != nil {
			return fmt.Errorf("expected_root_name_re: compile %q: %w", body, err)
		}
		cur.ExpectedRootNameRE = re
	case secMinSeries:
		return applyIntSection(body, "expected_min_series", &cur.ExpectedMinSeries)
	case secMaxSeries:
		return applyIntSection(body, "expected_max_series", &cur.ExpectedMaxSeries)
	case secSamplesPerSeries:
		return applyIntSection(body, "expected_samples_per_series", &cur.ExpectedSamplesPerSeries)
	case secSemanticChecks:
		appendNonEmptyLines(body, &cur.SemanticChecks)
	case secExpectStatus:
		return applyIntSection(body, "expect_status", &cur.ExpectedStatus)
	case secExpectGRPCCode:
		return applyGRPCCodeSection(body, &cur.ExpectedGRPCCode)
	}
	return nil
}

// applyGRPCCodeSection parses a -- expect_grpc_code -- body via
// parseGRPCCode and stores it. An empty body (a header with no content)
// is a no-op, matching applyIntSection's convention for the other
// optional integer sections.
func applyGRPCCodeSection(body string, dst *codes.Code) error {
	if body == "" {
		return nil
	}
	code, err := parseGRPCCode(body)
	if err != nil {
		return fmt.Errorf("expect_grpc_code: %w", err)
	}
	*dst = code
	return nil
}

// grpcCodeByName maps every documented grpc/codes.Code's canonical
// String() spelling (e.g. "InvalidArgument") back to its Code value, so
// -- expect_grpc_code -- can name a code the way test failures and
// grpcurl output already print it instead of forcing a corpus author to
// memorise the small integer wire value. Built from the codes package's
// own constants + their own String() method, rather than a hand-typed
// string table, so it can never drift from what codes.Code.String()
// actually produces.
var grpcCodeByName = buildGRPCCodeByName()

func buildGRPCCodeByName() map[string]codes.Code {
	known := []codes.Code{
		codes.OK, codes.Canceled, codes.Unknown, codes.InvalidArgument,
		codes.DeadlineExceeded, codes.NotFound, codes.AlreadyExists,
		codes.PermissionDenied, codes.ResourceExhausted, codes.FailedPrecondition,
		codes.Aborted, codes.OutOfRange, codes.Unimplemented, codes.Internal,
		codes.Unavailable, codes.DataLoss, codes.Unauthenticated,
	}
	m := make(map[string]codes.Code, len(known))
	for _, c := range known {
		m[c.String()] = c
	}
	return m
}

// maxKnownGRPCCode bounds the integer form -- expect_grpc_code -- accepts.
// codes.Unauthenticated (16) is the highest code the grpc/codes package
// defines as of the pinned dependency version — see buildGRPCCodeByName's
// list, the single source of truth this is derived from rather than a
// separately hand-typed number.
const maxKnownGRPCCode = codes.Unauthenticated

// parseGRPCCode parses a -- expect_grpc_code -- body as either an
// explicit codes.Code name (its canonical String() spelling, e.g.
// "InvalidArgument") or the equivalent small integer (e.g. "3"). Mirrors
// -- expect_status --'s int-only parsing, adjusted for gRPC's status-code
// domain: unlike HTTP status ints, codes.Code values are single small
// digits with no memorable convention of their own, so the name form is
// the one a corpus author will actually reach for.
//
// codes.OK is always rejected, regardless of which spelling names it —
// this axis exists to express rejection parity, and the ordinary
// body-diff path already covers the success case. That refusal is also
// what keeps CorpusCase.ExpectedGRPCCode's zero value unambiguous: it can
// only mean "section absent," never "explicitly expects OK."
func parseGRPCCode(body string) (codes.Code, error) {
	trimmed := strings.TrimSpace(body)
	var code codes.Code
	if n, err := strconv.Atoi(trimmed); err == nil {
		if n < 0 || n > int(maxKnownGRPCCode) {
			return 0, fmt.Errorf("integer code %d is outside the known range 0-%d", n, maxKnownGRPCCode)
		}
		code = codes.Code(n) //nolint:gosec // n is bounds-checked immediately above
	} else if c, ok := grpcCodeByName[trimmed]; ok {
		code = c
	} else {
		return 0, fmt.Errorf("unrecognised gRPC code %q (want an integer 0-%d or a codes.Code name like %q)", trimmed, maxKnownGRPCCode, codes.InvalidArgument)
	}
	if code == codes.OK {
		return 0, fmt.Errorf("OK is not a valid expectation — this axis exists to express rejection parity, not success parity, which the ordinary body-diff path already covers")
	}
	return code, nil
}

// appendNonEmptyLines splits `body` on newlines and appends every
// trimmed non-empty line to `*dst`. Pulled out so the multi-line
// subset assertions (expected_services / expected_values /
// expected_scopes / semantic_checks) share one parse path instead of
// four near-duplicates.
func appendNonEmptyLines(body string, dst *[]string) {
	if body == "" {
		return
	}
	for line := range strings.SplitSeq(body, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			*dst = append(*dst, s)
		}
	}
}

func applyIntSection(body, name string, dst *int) error {
	if body == "" {
		return nil
	}
	n, err := strconv.Atoi(body)
	if err != nil {
		return fmt.Errorf("%s: parse %q: %w", name, body, err)
	}
	*dst = n
	return nil
}

// validateCase checks the assembled case for required-field violations.
// Returns the case (with defaulted endpoint) ready to append.
func validateCase(cur CorpusCase, ord int) (CorpusCase, error) {
	if cur.Name == "" {
		return cur, fmt.Errorf("case missing -- name -- (case #%d)", ord)
	}
	if cur.Endpoint == "" {
		cur.Endpoint = endpointSearch
	}
	if !isTagEndpoint(cur.Endpoint) && cur.Query == "" && cur.Endpoint != endpointSearchRecent {
		return cur, fmt.Errorf("case %q missing -- query -- (search_recent and the four tag endpoints are the only kinds that may omit it)", cur.Name)
	}
	switch cur.Endpoint {
	case endpointSearch, endpointSearchRecent, endpointTraces, endpointTracesV2,
		endpointTagsV1, endpointTagsV2, endpointTagValuesV1, endpointTagValuesV2,
		endpointMetricsRange, endpointMetricsInstant:
	default:
		return cur, fmt.Errorf("case %q: unknown endpoint %q (want search | search_recent | traces | traces_v2 | tags_v1 | tags_v2 | tag_values_v1 | tag_values_v2 | metrics_range | metrics_instant)", cur.Name, cur.Endpoint)
	}
	if (cur.Endpoint == endpointTraces || cur.Endpoint == endpointTracesV2) && cur.TraceIDTemplate == "" {
		return cur, fmt.Errorf("case %q: endpoint=%s requires -- traceid_template --", cur.Name, cur.Endpoint)
	}
	if (cur.Endpoint == endpointTagValuesV1 || cur.Endpoint == endpointTagValuesV2) && cur.TagName == "" {
		return cur, fmt.Errorf("case %q: endpoint=%s requires -- tag_name --", cur.Name, cur.Endpoint)
	}
	if cur.Scope != "" && cur.Endpoint != endpointTagsV2 {
		return cur, fmt.Errorf("case %q: -- scope -- is only valid for endpoint=tags_v2 (got %s)", cur.Name, cur.Endpoint)
	}
	if err := validateTagAssertions(cur); err != nil {
		return cur, err
	}
	if cur.Spss != 0 && cur.Endpoint != endpointSearch {
		return cur, fmt.Errorf("case %q: -- spss -- is only valid for endpoint=search (got %s)", cur.Name, cur.Endpoint)
	}
	if cur.Spss < 0 {
		return cur, fmt.Errorf("case %q: -- spss -- must be positive (got %d)", cur.Name, cur.Spss)
	}
	if cur.Endpoint == endpointMetricsRange && cur.Step == "" {
		return cur, fmt.Errorf("case %q: endpoint=metrics_range requires -- step -- (e.g. \"60s\")", cur.Name)
	}
	if err := validateExpectedStatus(cur); err != nil {
		return cur, err
	}
	if err := validateExpectedGRPCCode(cur); err != nil {
		return cur, err
	}
	return cur, nil
}

// narrowingTagEndpoint reports whether the endpoint is a tag-discovery
// route that HONOURS the `q` narrowing parameter — the two V2 routes.
// Both the name and the value pair split the same way, and upstream's
// own code is why: only the V2 executors run ExtractConditionGroups over
// the request query, while the V1 ones reach storage with a bare scope
// (names) or a bare tag name (values) and no slot for a filter.
func narrowingTagEndpoint(ep string) bool {
	return ep == endpointTagsV2 || ep == endpointTagValuesV2
}

// unfilteredTagEndpoint reports whether the endpoint is a tag-discovery
// route that IGNORES `q` — the two V1 routes.
func unfilteredTagEndpoint(ep string) bool {
	return ep == endpointTagsV1 || ep == endpointTagValuesV1
}

// validateTagAssertions keeps a tag-discovery case honest about what it
// claims the route does with the assertions it carries. Every rule here is
// about the same failure: a case that passes whether or not the behaviour
// under test happened.
//
// The rules are stated over the endpoint's `q` CONTRACT rather than over
// endpoint names one at a time, so the name and value pairs cannot drift
// apart — the value routes were originally left out of the narrowing fix
// entirely (#1932), and a per-name rule set is exactly what let that gap
// sit undetected: the loader rejected the strict-subset assertion on the
// value endpoints, so no case could have caught the missing filter.
func validateTagAssertions(cur CorpusCase) error {
	// expected_absent_values is only read by assertTagsCase /
	// assertTagValuesCase, so allowing it anywhere else would let a case
	// carry an assertion that never runs — a green that proves nothing.
	if len(cur.ExpectedAbsentValues) != 0 && !isTagEndpoint(cur.Endpoint) {
		return fmt.Errorf("case %q: -- expected_absent_values -- is only valid for endpoint=tags_v1 / tags_v2 / tag_values_v1 / tag_values_v2 (got %s)", cur.Name, cur.Endpoint)
	}
	// `q` on a tag-discovery route means opposite things on the two
	// versions, and a case that sends one has to say which it is testing.
	//
	// A V2 route narrows by the query's condition groups, and a query that
	// yields none, or a group on an unscoped attribute, narrows nothing
	// (narrowingQuery). The two shapes need opposite assertions: a narrowing
	// query names something omitted by the smaller result, while a
	// non-narrowing one names something from the complete result and cannot
	// claim it is absent.
	if err := validateNarrowingTagAssertions(cur); err != nil {
		return err
	}
	// A V1 route does not take `q` — upstream drops it and answers the
	// whole window (LiveStore.SearchTags forwards only the scope into
	// SearchTagsV2; the V1 values executors take a bare tag name). So a V1
	// case sending one asserts the OPPOSITE: the entries the query does not
	// select are still there. Requiring expected_values and refusing
	// expected_absent_values keeps a case from re-encoding the narrowing
	// premise on the route that has none.
	if cur.Query != "" && unfilteredTagEndpoint(cur.Endpoint) {
		if len(cur.ExpectedAbsentValues) != 0 {
			return fmt.Errorf("case %q: endpoint=%s with a -- query -- cannot carry -- expected_absent_values -- (V1 ignores `q` and answers the unscoped set)", cur.Name, cur.Endpoint)
		}
		if len(cur.ExpectedValues) == 0 {
			return fmt.Errorf("case %q: endpoint=%s with a -- query -- requires -- expected_values -- (an entry only the spans the query does NOT select carry), otherwise the case cannot tell an ignored `q` from an honoured one", cur.Name, cur.Endpoint)
		}
	}
	return nil
}

// narrowingQuery reports whether reference Tempo narrows a tag-discovery
// lookup by q: q yields condition groups (traceql.ExtractConditionGroups) and
// none of them holds a condition on an unscoped attribute, which the storage
// layer answers with the unfiltered set.
func narrowingQuery(q string) bool {
	groups, err := traceql.ExtractConditionGroups(q)
	if err != nil || groups.Len() == 0 {
		return false
	}
	for _, part := range groups.Parts() {
		for _, branch := range part.Branches {
			if slices.ContainsFunc(branch, func(c traceql.FetchCondition) bool { return c.Attribute.Unscoped() }) {
				return false
			}
		}
	}
	return true
}

// validateNarrowingTagAssertions requires the body assertions that tell an
// honoured `q` from an ignored one. A status-parity case parses no body and
// carries none (validateExpectedStatus), so it is exempt.
func validateNarrowingTagAssertions(cur CorpusCase) error {
	if cur.Query == "" || !narrowingTagEndpoint(cur.Endpoint) || statusParityCase(cur) {
		return nil
	}
	if narrowingQuery(cur.Query) {
		if len(cur.ExpectedAbsentValues) == 0 {
			return fmt.Errorf("case %q: endpoint=%s with a narrowing -- query -- requires -- expected_absent_values -- (an entry the unscoped answer carries and the scoped one must not), otherwise the case cannot tell a honoured `q` from an ignored one", cur.Name, cur.Endpoint)
		}
		return nil
	}
	if len(cur.ExpectedAbsentValues) != 0 {
		return fmt.Errorf("case %q: endpoint=%s with a non-narrowing -- query -- cannot carry -- expected_absent_values -- (V2 answers the unfiltered set)", cur.Name, cur.Endpoint)
	}
	if len(cur.ExpectedValues) == 0 {
		return fmt.Errorf("case %q: endpoint=%s with a non-narrowing -- query -- requires -- expected_values -- from the unfiltered answer", cur.Name, cur.Endpoint)
	}
	return nil
}

// statusParityCase reports whether cur asserts a rejection status, over
// HTTP or gRPC, rather than a body.
func statusParityCase(cur CorpusCase) bool {
	return cur.ExpectedStatus != 0 || cur.ExpectedGRPCCode != codes.OK
}

// validateExpectedStatus enforces the status-parity axis's invariants.
// A zero ExpectedStatus (the default) skips every check below — the
// case is an ordinary body-diff case and none of this applies.
func validateExpectedStatus(cur CorpusCase) error {
	if cur.ExpectedStatus == 0 {
		return nil
	}
	if cur.ExpectedStatus < 400 || cur.ExpectedStatus > 599 {
		return fmt.Errorf("case %q: -- expect_status -- must be a 4xx/5xx code (got %d) — this axis exists to express rejection parity, not 2xx parity, which the ordinary body-diff path already covers", cur.Name, cur.ExpectedStatus)
	}
	if cur.Endpoint == endpointTraces || cur.Endpoint == endpointTracesV2 {
		return fmt.Errorf("case %q: -- expect_status -- is not supported on endpoint=%s (that endpoint runs through the proto-aware differ, which this axis does not cover)", cur.Name, cur.Endpoint)
	}
	if hasBodyShapeAssertion(cur) {
		return fmt.Errorf("case %q: -- expect_status -- cannot be combined with a body-shape assertion (expected_*/semantic_checks) — the status-parity path never parses the body", cur.Name)
	}
	return nil
}

// validateExpectedGRPCCode enforces the gRPC transport's status-parity
// axis's invariants (#1714) — the sibling of validateExpectedStatus. A
// zero ExpectedGRPCCode (the default, and the only value parseGRPCCode
// will ever accept for codes.OK, which it refuses) skips every check
// below — the case has no gRPC-side rejection expectation and none of
// this applies.
func validateExpectedGRPCCode(cur CorpusCase) error {
	if cur.ExpectedGRPCCode == codes.OK {
		return nil
	}
	if !grpcSupportsEndpoint(cur.Endpoint) {
		return fmt.Errorf("case %q: -- expect_grpc_code -- is not supported on endpoint=%s (no StreamingQuerier RPC exists for it — see grpc_diff.go's grpcSupportsEndpoint)", cur.Name, cur.Endpoint)
	}
	// Same rationale as validateExpectedStatus: diffStatusParityCaseGRPC
	// never parses either body, so a body-shape assertion alongside
	// expect_grpc_code would be silently dead corpus weight.
	if hasBodyShapeAssertion(cur) {
		return fmt.Errorf("case %q: -- expect_grpc_code -- cannot be combined with a body-shape assertion (expected_*/semantic_checks) — the gRPC status-parity path never parses the body", cur.Name)
	}
	return nil
}

// hasBodyShapeAssertion reports whether the case carries any assertion
// that requires a parsed response body. Shared by validateExpectedStatus
// and validateExpectedGRPCCode: both status-parity axes short-circuit
// before either body is ever parsed (diff.go's diffStatusParityCase,
// grpc_diff.go's diffStatusParityCaseGRPC), so any of these fields set
// alongside either axis would be an assertion that never runs.
func hasBodyShapeAssertion(cur CorpusCase) bool {
	switch {
	case cur.ExpectedMinTraces != 0, cur.ExpectedMaxTraces != 0,
		cur.ExpectedMinValues != 0, cur.ExpectedMaxValues != 0,
		len(cur.ExpectedValues) != 0, len(cur.ExpectedAbsentValues) != 0,
		len(cur.ExpectedScopes) != 0,
		len(cur.ExpectedServices) != 0, cur.ExpectedRootNameRE != nil,
		cur.ExpectedMinSeries != 0, cur.ExpectedMaxSeries != 0,
		cur.ExpectedSamplesPerSeries != 0, len(cur.SemanticChecks) != 0:
		return true
	}
	return false
}

// isTagEndpoint reports whether the given endpoint is one of the four
// tag / tag-values endpoints. None of them REQUIRES a TraceQL query: on
// all four the query is the optional `q` narrowing filter, honoured on
// the V2 halves and ignored on the V1 halves.
func isTagEndpoint(ep string) bool {
	switch ep {
	case endpointTagsV1, endpointTagsV2, endpointTagValuesV1, endpointTagValuesV2:
		return true
	}
	return false
}

// isKnownSection reports whether the given header name is a recognized
// body section (anything other than `name`, which is the case
// boundary).
func isKnownSection(name string) bool {
	switch name {
	case secQuery, secEndpoint, secTraceIDTemplate, secTagName, secScope,
		secStep, secSpss,
		secMinTraces, secMaxTraces, secMinValues, secMaxValues,
		secValues, secAbsentValues, secScopes, secServices, secRootNameRE,
		secMinSeries, secMaxSeries, secSamplesPerSeries, secSemanticChecks,
		secExpectStatus, secExpectGRPCCode:
		return true
	}
	return false
}

// parseCorpus is the unit-testable inner driver.
func parseCorpus(r io.Reader, source string) ([]CorpusCase, error) {
	var (
		out      []CorpusCase
		current  CorpusCase
		section  string
		buf      strings.Builder
		haveOpen bool
		lineNum  int
	)

	flushSection := func() error {
		body := stripCommentLines(buf.String())
		buf.Reset()
		return applySection(&current, section, body)
	}

	flushCase := func() error {
		if !haveOpen {
			return nil
		}
		v, err := validateCase(current, len(out)+1)
		if err != nil {
			return err
		}
		out = append(out, v)
		current = CorpusCase{}
		haveOpen = false
		return nil
	}

	handleHeader := func(name string) error {
		if haveOpen {
			if err := flushSection(); err != nil {
				return err
			}
		}
		switch {
		case name == secName:
			// New case starts. The `name` section is the canonical
			// case boundary (the first non-comment header).
			if err := flushCase(); err != nil {
				return err
			}
			haveOpen = true
			section = secName
		case isKnownSection(name):
			if !haveOpen {
				return fmt.Errorf("section %q outside a case (start with -- name --)", name)
			}
			section = name
		default:
			return fmt.Errorf("unknown section %q", name)
		}
		return nil
	}

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		lineNum++
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)

		if strings.HasPrefix(trimmed, "-- ") && strings.HasSuffix(trimmed, " --") {
			name := strings.TrimSpace(trimmed[3 : len(trimmed)-3])
			if err := handleHeader(name); err != nil {
				return nil, fmt.Errorf("%s:%d: %w", source, lineNum, err)
			}
			continue
		}

		if !haveOpen {
			// Skip leading comments / blank lines until the first `-- name --`.
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			return nil, fmt.Errorf("%s:%d: content before first '-- name --' header", source, lineNum)
		}

		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read corpus %q: %w", source, err)
	}

	// Final flushes.
	if haveOpen {
		if err := flushSection(); err != nil {
			return nil, fmt.Errorf("%s: trailing section: %w", source, err)
		}
		if err := flushCase(); err != nil {
			return nil, err
		}
	}

	if len(out) == 0 {
		return nil, fmt.Errorf("%s: corpus is empty", source)
	}
	return out, nil
}
