// Package spec — parity exemption declarations.
//
// This file defines the optional `parity_exempt:` section: the other half
// of the closure the `parity:` section (parity.go) leaves open. A fixture
// is either enrolled against a real reference engine (`parity:`) or it
// declares, in a reviewed and closed vocabulary, structurally WHY it
// cannot be — never neither. test/regression's
// TestParityCoverageIsComplete is what enforces the "never neither"
// half; this file is what keeps the declared reason honest rather than a
// free-form excuse.
//
// Whether a declared reason is still TRUE is re-checked on every chdb run:
// RunParity (parity_chdb.go) runs every exempt fixture against the full
// contract its query language would carry, and exemptionVerdict accepts
// only the evidence that proves the DECLARED reason — the comparator
// refusal class, or the actual disagreement, that
// exemptionEvidenceByReason pairs with it. Agreement means the gap the
// reason names has closed and the fixture must enrol; a refusal or
// disagreement of another kind means the fixture cites the wrong reason.
//
// # Why a new section rather than a new value inside `parity:`
//
// compareSampleValue's own doc comment already rejected a new required
// `parity:` key for a narrower reason (a float tolerance) because
// LoadParity treats every key as required on every enrolled fixture, so
// adding one would force an edit onto every already-enrolled fixture. The
// same argument applies here with more force: an exemption fixture has no
// oracle, no endpoint and no scope to declare. Bolting `status: exempt`
// onto the `parity:` vocabulary would either make those three keys
// conditionally required — reintroducing exactly the "some keys are
// required, some aren't" ambiguity LoadParity's error path exists to
// prevent — or force meaningless placeholder values onto every exemption.
// A separate section, mutually exclusive with `parity:` (enforced by
// TestParityCoverageIsComplete), keeps both shapes simple and keeps
// LoadParity's "every key required" invariant intact for the shape it was
// built for.
//
// # Why the reason is a closed vocabulary and not free text
//
// A `reason: <anything>` line would be indistinguishable from the
// allow-list invariant 7 forbids: any excuse, once typed, would silently
// satisfy the corpus-completeness gate. Restricting `reason` to a small,
// closed set of claims — never "flaky", never a fixture-specific excuse —
// keeps the escape hatch auditable: TestParityExemptVocabulariesAreClosed
// pins the set, and widening it is a reviewed source-line change, not a
// per-fixture opt-out. Every reason but one is STRUCTURAL, a claim about
// what the reference can be shown. The exception, [ReasonOpenDefect], names
// a cerberus bug and must cite the issue that owns its fix.
// `detail:` carries the free-text, fixture-specific explanation a reviewer
// needs; it is checked for being non-empty, and for an open-defect
// exemption for carrying that citation.
package spec

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// issueCitation matches a GitHub issue reference, the citation a
// [ReasonOpenDefect] exemption's detail must carry.
var issueCitation = regexp.MustCompile(`#[0-9]+\b`)

// SectionParityExempt is the TXTAR section name a fixture carries to
// declare, instead of enrolling, why it cannot be compared against a
// reference engine.
const SectionParityExempt = "parity_exempt"

// Exemption reasons. Each is a claim about the fixture's STRUCTURE, never
// about its current state of being un-gotten-to — see the package doc.
const (
	// ReasonNondeterministicSelection covers an operator whose own
	// reference implementation documents its survivor/answer set as
	// implementation-defined (PromQL's limitk tie-break, confirmed
	// against prometheus/promql/engine.go: LIMITK keeps whichever K
	// series arrive first in the input matrix's iteration order, an
	// order neither engine promises, versus cerberus's own
	// `row_number() OVER ()` with no ORDER BY). There is no "reference
	// answer" for a second implementation to agree with, however
	// faithfully it reimplements the operator.
	//
	// This is NOT the reason for limit_ratio: that sampler is
	// hash-based on the label set (HashRatioSampler in the same file),
	// and cerberus's `xxHash64` predicate reproduces the reference
	// stringlabels encoding bit-for-bit (see lowerLimitRatio's own
	// doc comment) — limit_ratio fixtures are enrollable, not exempt.
	ReasonNondeterministicSelection = "nondeterministic-selection"

	// ReasonNoComparableOracle covers a fixture whose answer shape has
	// no comparator wired into RunParity — a real upstream HTTP concept
	// that simply is not one of the `endpoint:`-dispatched comparisons
	// RunParity performs today. The upstream endpoint exists; RunParity's
	// dispatch table does not reach it.
	//
	// On the Prometheus side that is a label-name list, a label-value
	// list, or an exemplar array, none of which is Sample-shaped. On the
	// Tempo side it is a query whose answer is not a SPANSET: a
	// spanset-aggregation projection (`| count() > N`, whose rows carry a
	// per-trace Value rather than a span) or a metrics-pipeline one
	// (`| rate()`, `| compare(...)`), which produce a time series.
	// runTempoParity compares WHICH SPANS matched and nothing else, so
	// neither shape has a comparison to make — see
	// spanIdentitiesOfExpectedRows, which errors on any row that is not
	// the canonical four-column span shape rather than comparing a subset.
	//
	// A fixture in this class must not be enrolled just because its
	// answer happens to be EMPTY today. A zero-row aggregate projection
	// never reaches the shape check, so it would pass while asserting a
	// comparison its projection cannot support, and would begin failing
	// on the shape the moment its seed produced a matching row.
	ReasonNoComparableOracle = "no-comparable-oracle"

	// ReasonRejectionOnly covers a fixture whose query must be REJECTED
	// rather than answered. Neither RunRoundTrip (needs `seed:` +
	// `expected_rows:`) nor RunParity (needs a round trip on top of
	// that) has a shape for an expected error; the executable assertion
	// lives in a dedicated Go test instead (see each fixture's own
	// header comment for the exact test).
	ReasonRejectionOnly = "rejection-only"

	// ReasonVacuousEmptyInput covers a fixture whose query reads a
	// SELECTOR (confirmed by RunParity's own exprReadsSeries — a
	// VectorSelector or MatrixSelector genuinely present in the parsed
	// expression) but whose seed intentionally provisions zero rows in
	// every table that selector could read. evaluatePrometheusParity
	// already refuses this case at runtime (see its own doc comment: "a
	// genuinely empty series set is only a vacuous check ... when the
	// query reads one"), so enrolling would not check cerberus against
	// the reference engine, it would check cerberus against a reference
	// engine handed no data to disagree with — every candidate answer
	// passes, so a real lowering bug in the selector path would pass
	// too. This is a fact about the SEED, not about the operator: it is
	// the reverse of ReasonNoComparableOracle (whose gap is in
	// RunParity's own dispatch table, not in the fixture's data).
	//
	// This is NOT the reason for a query that reads no selector at all
	// — `pi()`, `time()`, `vector(N)`, the zero-argument date functions,
	// and any of those same shapes used as a subquery inner — whose
	// zero-series seed is not vacuous but the query's own correct,
	// data-independent input (exprReadsSeries returns false for all of
	// them; see pi_constant.txtar, hour_default.txtar, and
	// subquery_inner_anchor_synthesised.txtar, all enrolled with a real
	// `parity:` section for exactly that reason).
	ReasonVacuousEmptyInput = "vacuous-empty-input"

	// ReasonDuplicateTimestampSeed covers a fixture whose seed
	// DELIBERATELY carries two metric samples at one (series, timestamp)
	// with DIFFERENT values, in order to pin how cerberus's own emitted
	// shape treats that pair. Like [ReasonVacuousEmptyInput] this is a
	// fact about the SEED rather than about the operator.
	//
	// Which of the two survives is implementation-defined on both sides.
	// Prometheus's TSDB appender stores at most one sample per (series,
	// timestamp): parityoracle/promql/oracle.go's appendSeries feeds a
	// real teststorage head, and the second sample is dropped at commit,
	// so the survivor is whichever arrived first — a fact about the
	// appender and about ingestion order, not about PromQL. ClickHouse
	// keeps both rows, and which one a lowering surfaces depends on the
	// emitted shape: the sorted-slab over_time path sums both, the
	// array-fold path's arraySort(groupArray((ts, value))) breaks the tie
	// by VALUE, and the rate family deduplicates by design. So the
	// reference has no answer for cerberus to agree with, however
	// faithfully it reimplements the operator.
	//
	// The contract such a fixture pins is not lost with the enrolment: it
	// is pinned by a cerberus-vs-cerberus differential over the same seed
	// (internal/promql/duplicate_timestamp_seed_chdb_test.go), a sharper
	// oracle than a reference backend for this question — it compares the
	// strategy under test against the fan-out strategy it must agree
	// with, rather than against an engine that discarded one of the
	// samples before evaluating anything.
	//
	// This is NOT the reason for a duplicate whose rows carry IDENTICAL
	// values. Prometheus still keeps one row there and ClickHouse still
	// keeps two, so a counting reducer can still diverge — but that
	// divergence has a RIGHT answer (the reference's) and cerberus can be
	// made to match it, which is an ordinary bug to fix at the source
	// rather than a structural claim.
	// increase_duplicate_timestamp_dedup.txtar seeds exactly that, stays
	// ENROLLED, and passes because the rate family deduplicates.
	ReasonDuplicateTimestampSeed = "duplicate-timestamp-seed"

	// ReasonOpenDefect covers a fixture whose answer differs from the
	// reference because of a cerberus defect an OPEN GitHub issue tracks.
	// The `detail:` must cite that issue as `#<number>`; LoadParityExempt
	// checks that a citation is there, not that the issue is open, so
	// review owns that half.
	//
	// It is kept live by an actual disagreement — any disagreement, not
	// only the one the cited issue describes, so a second defect in the
	// same fixture stays hidden behind it until the first is fixed. Once
	// the cited defect is the fixture's only difference and is fixed, the
	// comparison agrees, or for a log query differs by the synthesised
	// `detected_level` label alone; [exemptionVerdict] reports both as a
	// stale exemption, the second naming [ScopeExceptDetectedLevel] to
	// enrol under.
	//
	// This is NOT a reason for a structural obstacle — an answer the
	// reference cannot produce, a shape the comparator cannot read. Those
	// have their own reasons, each proven by the refusal that names the
	// obstacle. This one names a bug to fix, and the issue it cites is
	// where that fix is owned.
	ReasonOpenDefect = "open-defect"

	// ReasonStructuredMetadataUnobservable covers a LogQL fixture whose
	// answer depends on data upstream's in-process querier never puts in
	// front of its engine.
	//
	// [logql.NewMockQuerier] is that querier, and its processStream /
	// processSeries helpers call the pipeline with `labels.EmptyLabels()`
	// for structured metadata, so an entry's StructuredMetadata is
	// DISCARDED before evaluation begins. Cerberus carries structured
	// metadata in LogAttributes and severity in SeverityText, and folds
	// both into the synthesised `detected_level` label and into `level`
	// grouping keys. None of that has any counterpart the reference can
	// be handed.
	//
	// The class therefore has two faces, and both are this one reason:
	// a seed that POPULATES LogAttributes or SeverityText, which
	// parity_loki_chdb.go's rejectOpaqueColumn refuses at read time; and
	// an answer carrying the `detected_level` label cerberus synthesises
	// even when severity is absent (as `unknown`), which reaches the
	// comparator as a label-set difference instead. Upstream produces
	// `detected_level` at INGESTION, in a level-discovery step the
	// in-process querier does not run, so the label cannot appear on the
	// reference side at any value — not even as absent-meaning-unknown.
	//
	// In a METRIC answer the label is part of series identity: setting it
	// aside can merge two of cerberus's series into one whose value no
	// reference series holds, so the detected_level face stays this
	// reason there. A LOG query's entries carry no value to merge, so a
	// log answer that differs by that label alone is not in this class:
	// the log-stream comparator sets the label aside only when it is the
	// whole difference, and the fixture enrols with
	// [ScopeExceptDetectedLevel], every other axis compared.
	//
	// A quiet subset comparison over the remaining columns is deliberately
	// not offered. It would run, pass, and prove nothing about the axis it
	// dropped, which is the hollow green the whole parity layer exists
	// to eliminate.
	ReasonStructuredMetadataUnobservable = "structured-metadata-unobservable"

	// ReasonReferenceShardedPathOnly covers a fixture whose operator the
	// reference engine implements ONLY on its sharded query path, which
	// the in-process oracle deliberately does not run.
	//
	// `approx_topk` is the case. Upstream's pkg/logql/optimize.go
	// rewrites it — unconditionally, on the unsharded path too — into
	// `topk(k, CountMinSketchEval<__count_min_sketch__(...)>)`, and the
	// CountMinSketchEvalExpr evaluator consumes sketches that only the
	// sharded downstream path produces. test/spec/parityoracle/logql
	// runs [logql.NewMockQuerier] with mockQuerierShards = 0, because
	// sharding would change which streams a query observes for a reason
	// that has nothing to do with the lowering under test. So the
	// reference yields an empty vector — no error, no panic, no answer.
	//
	// Raising the oracle's shard count for this one fixture is not the
	// fix hiding behind this reason. It would be a per-fixture knob on
	// the oracle's own configuration, which is the shape invariant 7
	// forbids, and it would change the observed stream set for every
	// other fixture sharing the session.
	ReasonReferenceShardedPathOnly = "reference-sharded-path-only"
	// ReasonReferenceFetchLayer covers a TraceQL fixture whose reference
	// answer is produced partly OUTSIDE the spanset pipeline the oracle
	// evaluates. test/spec/parityoracle/traceql runs upstream Tempo's
	// pipeline over every span it is handed; reference `/api/search`
	// additionally has a FETCH layer that narrows and, for some shapes,
	// decides the answer outright. Where the two disagree they disagree
	// about what was READ, not about the query.
	//
	// Four shapes fall in this class:
	//
	//   - a `search_limit:` that binds on the reference answer: one
	//     smaller than the number of traces the reference names. Upstream
	//     truncates to the limit in its fetch layer, which the oracle does
	//     not model, so the two answers would differ about how many traces
	//     were RETURNED, not about the query.
	//     parity_tempo_chdb_agpl_oracle.go's rejectBindingLimit refuses
	//     that fixture outright rather than comparing across the
	//     difference. A `search_window:` is not in this class: the harness
	//     models its fetch-layer half, handing the oracle every span of each
	//     trace whose time range overlaps the window (selectTraces).
	//
	//   - a spanset filter whose answer depends on the spans the fetch
	//     layer returns: a NOT, which hands that layer its operand's
	//     conditions un-negated (`{ !(kind = server) }` fetches the server
	//     spans and answers none), a span-free operand of an OR, and a
	//     literal on the left of an ordering comparison. Reference
	//     `/api/search` evaluates the filter over the fetched spans only,
	//     which internal/traceql/fetch_layer.go reproduces. The in-process
	//     engine, having no fetch layer, evaluates it over every span
	//     instead — so the oracle and the endpoint disagree, and cerberus
	//     matches the endpoint, which is the contract it ships.
	//
	//   - `<attribute> = nil`, whose answer upstream produces with the
	//     fetch layer and the pipeline acting as two halves of ONE
	//     mechanism. The grammar rewrites `= nil` to the unary
	//     `OpNotExists` (Tempo's expr.y), and that operator does not test
	//     for a nil Static — ast_execute.go compares the resolved value
	//     against the Static STRING "nil". The sentinel is written by the
	//     FETCH layer: vparquet4's block_traceql.go turns an OpNotExists
	//     condition into a key-absence iterator
	//     (NewIncludeNilStringEqualPredicate + NilSyncIterator) and its
	//     collector materialises the absent key as NewStaticString("nil").
	//     An in-process engine handed hand-built spans holds only the
	//     second half, so the sentinel is never written and `= nil`
	//     matches nothing at all — not even the spans that genuinely lack
	//     the attribute. Cerberus answers those spans, which is what real
	//     `/api/search` answers; upstream's own
	//     TestBackendNilKeyBlockSearchTraceQL pins that through Fetch.
	//     The mirror-image `!= nil` is OpExists, which reads the Static's
	//     type directly and needs no fetch-layer cooperation, so those
	//     fixtures ARE enrolled and pass.
	//
	//   - a span carrying MORE THAN ONE event or more than one link.
	//     vparquet4 decodes every event's attributes into one flat
	//     `event.` scope and every link's into one flat `link.` scope, and
	//     per-record matching is the fetch layer's iterator join, not the
	//     pipeline's. With two events the flat scope can hold one key
	//     twice, AttributeFor answers with whichever came first, and the
	//     in-process oracle would report a confident wrong answer where
	//     real Tempo matches on the other event.
	//     test/spec/parityoracle/traceql's validateChildRecords refuses
	//     that span outright rather than guessing, for the same reason
	//     rejectBindingLimit refuses the first shape.
	//
	// This is NOT a reason for an ordinary disagreement about a query
	// both layers evaluate the same way. It requires a NAMED mechanism
	// outside the pipeline that accounts for the difference.
	ReasonReferenceFetchLayer = "reference-fetch-layer"

	// ReasonTraceLongerThanLookback covers a TraceQL fixture whose seed holds
	// a trace longer than the maximum trace duration
	// (schema.Traces.MaxTraceDuration) and which pins cerberus's answer for
	// it. Cerberus reads every per-trace value — rootName, rootServiceName,
	// traceDuration — from the request window widened by that setting on
	// both sides and clips the trace beyond it; the reference reads the
	// stored trace whole. The two answers differ by that bound, which is
	// cerberus's own documented contract (docs/operations.md, "Maximum trace
	// duration"), not a gap in the oracle: the harness hands the oracle every
	// span of each trace that overlaps the window, as the reference fetch
	// layer reads it.
	//
	// It is proven only by an actual disagreement. A fixture under it whose
	// trace fits the setting agrees with the reference, so the exemption
	// goes stale and the fixture must be enrolled instead.
	ReasonTraceLongerThanLookback = "trace-longer-than-lookback"

	// ReasonEmittedSQLOnly covers a fixture that carries neither `seed:`
	// nor `expected_rows:`. What it pins is the emitted SQL — that a
	// request window is folded into the leaf scan, say — and it never
	// executes anything. There is no answer for a reference engine to
	// compare against, so the exemption is not a limitation of any
	// oracle but a fact about what the fixture asserts.
	//
	// RunParity already refuses such a fixture by name: a `parity:`
	// section on a fixture with no executable round trip is a fatal
	// error, because the parity check reads the seeded rows back out of
	// chDB and there are none.
	//
	// This is NOT a licence to leave a fixture unseeded in order to
	// avoid enrolling it. The claim is about a fixture whose PURPOSE is
	// the emitted SQL; a fixture that asserts an answer needs a seed and
	// an enrolment.
	ReasonEmittedSQLOnly = "emitted-sql-only"

	// ReasonDuplicateSpanSeed covers a TraceQL fixture whose seed
	// DELIBERATELY delivers the same (TraceId, SpanId) on more than one
	// row, in order to pin how cerberus's emitted shape treats the
	// repeat — at-least-once redelivery, or the same span rewritten with
	// its attribute Map keys in a different order. It is the TraceQL
	// sibling of [ReasonDuplicateTimestampSeed], and like it a fact
	// about the SEED rather than about the operator.
	//
	// Span identity IS the comparison key: runTempoParity compares two
	// SETS of (TraceID, SpanID), and spanIdentitiesOfExpectedRows
	// rejects a repeated identity outright because a set cannot express
	// "the same span twice". The reference engine, handed the duplicate
	// rows, has no answer to that question either — upstream's own
	// storage deduplicates before the pipeline sees the spans, so it
	// never observes the repeat these fixtures exist to provoke.
	//
	// This is NOT a reason for a fixture that merely HAPPENS to seed two
	// spans with equal attributes under distinct span ids. Those are
	// distinct spans on both sides, they compare normally, and any
	// disagreement about them is an ordinary bug to fix at the source.
	ReasonDuplicateSpanSeed = "duplicate-span-seed"

	// ReasonOracleUntypedAttributes covers a TraceQL fixture whose query
	// needs an attribute read as a NUMBER (or boolean, or duration) in a
	// shape the in-process oracle's attrTypeHints mechanism
	// (test/spec/parityoracle/traceql/oracle.go's collectAttrTypeHints,
	// #3259) cannot see. The oracle reads a Map(String, String) attribute
	// as the type the QUERY's own literal implies — the same per-comparison
	// coercion cerberus's lowering performs on the identical column — but
	// only for an attribute that is itself ONE OPERAND of a comparison
	// whose other operand is a coercible literal. Every other route to a
	// typed reading leaves the attribute a String static:
	//
	//   - an attribute reached through arithmetic (`span.a + span.b > 10`,
	//     attribute_arithmetic_add.txtar), where the literal is compared
	//     against the sum, not the attribute;
	//   - an attribute reached through a unary minus (`-span.x > -3`,
	//     unary_minus_attr.txtar; `-(span.a + span.b) < -10`,
	//     unary_minus_arith.txtar), where the reference engine's own
	//     evaluator then fails with "expected a numeric, but got
	//     TypeString";
	//   - an attribute compared against an INTRINSIC rather than a literal
	//     (`duration > span.budget_ns`,
	//     duration_gt_attr_type_mismatch.txtar).
	//
	// Those four are the wearers today; a plain literal comparison
	// (bool_attr.txtar, unscoped_bool_attr.txtar) is enrolled for real, and
	// so are the `.name` / `.duration` / `.status` collision fixtures, whose
	// STRING literals never needed this reason. The `detail` must name the
	// exact shape attrTypeHints could not see, never restate the reason.
	//
	// This is NOT a reason for a comparison against a string literal
	// (nothing needs coercing) nor for an intrinsic-only query (intrinsics
	// arrive typed from their own columns).
	ReasonOracleUntypedAttributes = "oracle-untyped-attributes"

	// ReasonReferenceIntrinsicUnsupported covers a fixture whose query
	// uses an intrinsic the reference engine itself does not implement.
	// Upstream Tempo's evaluator rejects `parent` outright — "intrinsic
	// (parent) not yet supported" — so there is no reference answer for
	// cerberus to agree with, whatever it does.
	//
	// This is the opposite of ReasonNoComparableOracle, and the two must
	// not be confused: that one names a gap in RunParity's own dispatch
	// table, where the upstream endpoint exists and this harness cannot
	// reach it. Here the harness reaches the engine perfectly well and
	// the ENGINE declines.
	//
	// It is also not ReasonReferenceFetchLayer: nothing outside the
	// pipeline supplies the answer, because there is no answer.
	ReasonReferenceIntrinsicUnsupported = "reference-intrinsic-unsupported"

	// ReasonReferenceRejectedQuery covers a fixture whose query TEXT the
	// reference engine's own parser refuses while cerberus accepts it —
	// Loki's grammar rejects `{service_name=~".*"}` ("queries require at
	// least one regexp or equality matcher that does not have an
	// empty-compatible value") where cerberus's permissive parser admits
	// it. There is no reference answer whatever the data, because the
	// reference never gets past the text.
	//
	// It is the sibling of ReasonReferenceIntrinsicUnsupported, and the two
	// must not be confused: that one names a feature upstream declares
	// "not yet supported" — a gap upstream will close, after which the
	// fixture becomes enrollable — while this one names a shape upstream's
	// grammar refuses by design, a boundary cerberus deliberately sits
	// outside of. Both are the engine's own verdict, so both are proven by
	// the same refusal.
	ReasonReferenceRejectedQuery = "reference-rejected-query"

	// ReasonReferencePipelineError covers a LogQL fixture whose seed
	// deliberately provokes a PIPELINE ERROR — a line the unwrap stage
	// cannot parse, say — in order to pin how that failure is carried.
	//
	// The two engines carry it at different layers. Upstream aborts the
	// whole query and answers with an error, so there are no samples to
	// compare. Cerberus carries the failure as data: the offending series
	// comes back as a zero-valued row wearing `__error__` and
	// `__error_details__` labels, and internal/api/loki's
	// pipelineErrorFor turns that row into the same error RESPONSE at the
	// HTTP layer. The two therefore agree on the wire and differ only in
	// the row layer this comparator reads, which is the one layer where
	// the fixture's contract lives.
	//
	// This is NOT a reason for a fixture that merely happens to produce
	// an error the harness finds inconvenient. It requires the error to
	// be the fixture's OWN subject, visible as an `__error__` label in
	// its `expected_rows:`.
	ReasonReferencePipelineError = "reference-pipeline-error"
)

// parityExemptReasons is the single source of truth for the `reason`
// key's closed vocabulary. `detail` is deliberately absent from this
// list: it is free text, which LoadParityExempt checks for being non-empty
// and, under [ReasonOpenDefect], for an issue citation.
var parityExemptReasons = []string{
	ReasonNondeterministicSelection,
	ReasonNoComparableOracle,
	ReasonRejectionOnly,
	ReasonVacuousEmptyInput,
	ReasonDuplicateTimestampSeed,
	ReasonOpenDefect,
	ReasonStructuredMetadataUnobservable,
	ReasonReferenceShardedPathOnly,
	ReasonReferenceFetchLayer,
	ReasonTraceLongerThanLookback,
	ReasonEmittedSQLOnly,
	ReasonDuplicateSpanSeed,
	ReasonOracleUntypedAttributes,
	ReasonReferenceIntrinsicUnsupported,
	ReasonReferenceRejectedQuery,
	ReasonReferencePipelineError,
}

// ParityExemptReasons returns the accepted `reason` values, sorted.
// Exported for the contract test, mirroring ParityValues.
func ParityExemptReasons() []string {
	vals := append([]string(nil), parityExemptReasons...)
	sort.Strings(vals)
	return vals
}

// ParityExempt is the parsed `parity_exempt:` section.
type ParityExempt struct {
	// Reason is the closed-vocabulary structural claim.
	Reason string

	// Detail is the fixture-specific, human-authored explanation. Never
	// empty — see LoadParityExempt.
	Detail string
}

// LoadParityExempt parses a fixture's `parity_exempt:` section.
//
// The bool reports whether the fixture declared an exemption at all. A
// fixture with neither this section nor `parity:` is not caught here —
// see TestParityCoverageIsComplete, the sibling check that makes
// "neither" a failure.
//
// A fixture WITH the section but a malformed body IS an error, for the
// same reason LoadParity treats a malformed `parity:` body as an error: a
// typo must fail loudly, not quietly stop counting as either enrolled or
// exempt.
func LoadParityExempt(c *Case) (*ParityExempt, bool, error) {
	body, ok := c.Section(SectionParityExempt)
	if !ok {
		return nil, false, nil
	}

	got := map[string]string{}
	for i, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, value, found := strings.Cut(line, ":")
		if !found {
			return nil, false, fmt.Errorf(
				"%s section line %d: %q is not `key: value`", SectionParityExempt, i+1, line,
			)
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)

		if _, dup := got[key]; dup {
			return nil, false, fmt.Errorf("%s section: key %q appears twice", SectionParityExempt, key)
		}

		switch key {
		case "reason":
			if !slices.Contains(ParityExemptReasons(), value) {
				return nil, false, fmt.Errorf(
					"%s section: key %q has value %q (accepted: %s)",
					SectionParityExempt, key, value, strings.Join(ParityExemptReasons(), ", "),
				)
			}
		case "detail":
			if value == "" {
				return nil, false, fmt.Errorf(
					"%s section: key %q must not be empty — it is the reviewed, fixture-specific "+
						"explanation a `reason:` category alone cannot carry",
					SectionParityExempt, key,
				)
			}
		default:
			return nil, false, fmt.Errorf(
				"%s section: unknown key %q (accepted: detail, reason)", SectionParityExempt, key,
			)
		}
		got[key] = value
	}

	for _, key := range []string{"detail", "reason"} {
		if _, present := got[key]; !present {
			return nil, false, fmt.Errorf("%s section: missing required key %q", SectionParityExempt, key)
		}
	}
	if got["reason"] == ReasonOpenDefect && !issueCitation.MatchString(got["detail"]) {
		return nil, false, fmt.Errorf(
			"%s section: reason %q requires a `detail:` citing the open issue that tracks the "+
				"defect as #<number>, got %q", SectionParityExempt, ReasonOpenDefect, got["detail"],
		)
	}

	return &ParityExempt{Reason: got["reason"], Detail: got["detail"]}, true, nil
}
