package traceql_test

import (
	"context"
	"testing"

	tempo "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestUnbackedIntrinsicComparisonsLowerConstant pins the parity contract
// for comparisons against intrinsics the OTel-CH span-row schema cannot
// answer at all — no per-span column AND no per-trace aggregate lowering
// (per-span childCount, per-event timeSinceStart, instrumentation-scoped
// attributes). Reference Tempo's `/api/search` ACCEPTS each of these —
// the absent operand resolves to StaticNil and the comparison evaluates
// StaticFalse, so the query returns a 2xx empty result, not a 4xx. The
// rejection-parity layer flagged the old loud-422 behaviour as a
// wrong_rejection. Cerberus now lowers them to a constant-false
// predicate, matching reference's status class (2xx) and its
// matches-nothing semantics. The earlier worry — a silent
// `SpanAttributes['rootName']` map lookup returning a confidently-wrong
// result — does not apply: a constant-false predicate is the *correct*
// answer, not a guess.
//
// The trace-scoped root-identity intrinsics (rootName / rootServiceName
// / traceDuration, bare or trace:-scoped spelling) used to be classified
// here too; they now have a real correlated-subquery lowering instead
// — see TestTraceScopedIntrinsicsLowerRealSubquery and issue #1711.
func TestUnbackedIntrinsicComparisonsLowerConstant(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()

	for _, q := range []string{
		`{ span:childCount > 0 }`,
		`{ event:timeSinceStart > 1ms }`,
		`{ instrumentation.deployment = "blue" }`,
		`{ instrumentation.deployment != "blue" }`,
	} {
		expr, err := tempo.Parse(q)
		if err != nil {
			t.Fatalf("Parse(%q): %v", q, err)
		}
		if _, err := lowerMatching(context.Background(), expr, s); err != nil {
			t.Errorf("Lower(%q): want successful constant lowering, got error: %v", q, err)
		}
	}
}

// TestTraceScopedIntrinsicsLowerRealSubquery pins the supported half of
// the trace-scoped root-identity surface split out of
// TestUnbackedIntrinsicComparisonsLowerConstant by issue #1711: a
// comparison against rootName / rootServiceName / traceDuration (bare or
// trace:-scoped spelling) now lowers to a real `TraceId IN (<per-trace
// aggregate>)` predicate — never the constant-false fold — regardless of
// which side of the comparison carries the intrinsic, or whether the
// comparison is an equality, an ordering, or a regex match. The exact
// SQL shape is pinned by the test/spec/traceql/trace_scoped_*.txtar
// fixtures; this test pins the flipped-operand and regex forms those
// fixtures don't cover.
func TestTraceScopedIntrinsicsLowerRealSubquery(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()

	for _, q := range []string{
		`{ rootName = "GET /home" }`,
		`{ "GET /home" = rootName }`,
		`{ rootServiceName =~ "front.*" }`,
		`{ traceDuration > 100ms }`,
		`{ trace:rootName = "GET /home" }`,
		`{ trace:rootService = "frontend" }`,
		`{ trace:duration > 100ms }`,
	} {
		expr, err := tempo.Parse(q)
		if err != nil {
			t.Fatalf("Parse(%q): %v", q, err)
		}
		plan, err := lowerMatching(context.Background(), expr, s)
		if err != nil {
			t.Fatalf("Lower(%q): %v", q, err)
		}
		filter, ok := plan.(*chplan.Filter)
		if !ok {
			t.Fatalf("Lower(%q): want *chplan.Filter, got %T", q, plan)
		}
		if _, isConst := filter.Predicate.(*chplan.LitBool); isConst {
			t.Errorf("Lower(%q): predicate folded to a constant LitBool; want a real TraceId IN (subquery) predicate", q)
		}
		if _, ok := filter.Predicate.(*chplan.InSubquery); !ok {
			t.Errorf("Lower(%q): predicate = %T, want *chplan.InSubquery", q, filter.Predicate)
		}
	}
}

// TestNestedIntrinsicsLowerInComparisons pins the supported half of the
// nested-intrinsic surface: event:name / link:traceID / link:spanID in
// comparisons lower to NestedArrayExists against the Events / Links
// Nested subfields (the SQL shape is pinned by the
// test/spec/traceql/*_intrinsic.txtar fixtures; this test pins the
// flipped-operand form those fixtures don't cover).
func TestNestedIntrinsicsLowerInComparisons(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()

	for _, q := range []string{
		`{ event:name = "exception" }`,
		`{ event:name =~ "exc.*" }`,
		`{ "exception" = event:name }`,
		`{ link:traceID = "a0000000000000000000000000000001" }`,
		`{ link:spanID != "0000000000000001" }`,
	} {
		expr, err := tempo.Parse(q)
		if err != nil {
			t.Fatalf("Parse(%q): %v", q, err)
		}
		if _, err := lowerMatching(context.Background(), expr, s); err != nil {
			t.Errorf("Lower(%q): unexpected error: %v", q, err)
		}
	}
}

// TestChildCountAnswersOneStatusClassForEveryOperator pins that
// `childCount` gives ONE answer across operators instead of two.
//
// The OTel-CH span row carries no child count, so the intrinsic is
// absent from every span. Cerberus resolves that the way it resolves
// every other unbacked carrier — a constant-false predicate, i.e. a
// 2xx empty result — which is the class
// TestUnbackedIntrinsicComparisonsLowerConstant already pins for
// `{ span:childCount > 0 }` and which the surface-parity oracle
// (upstream traceql.Parse + traceql.Validate, which accepts the shape)
// agrees with.
//
// `!= nil` used to be the one operator that errored instead, so the
// same query family answered 4xx or 2xx depending on which comparison
// the user wrote. `= nil` is asserted alongside as the case that
// legitimately still rejects: upstream's own validate rule forbids
// `<intrinsic> = nil` for EVERY intrinsic, so it is not a childCount
// inconsistency — and keeping it here stops a "fix" that simply
// accepted everything from passing. That one rejects at PARSE since
// #3260, the stage the reference rejects it in, so it is asserted
// against Parse rather than Lower.
func TestChildCountAnswersOneStatusClassForEveryOperator(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()

	for _, q := range []string{
		`{ span:childCount > 2 }`,
		`{ span:childCount = 2 }`,
		`{ span:childCount != 2 }`,
		`{ 2 < span:childCount }`,
		`{ span:childCount != nil }`,
	} {
		expr, err := tempo.Parse(q)
		if err != nil {
			t.Fatalf("Parse(%q): %v", q, err)
		}
		if _, err := lowerMatching(context.Background(), expr, s); err != nil {
			t.Errorf("Lower(%q): want a constant-false lowering (2xx empty), got error: %v", q, err)
		}
	}

	const rejected = `{ span:childCount = nil }`
	if _, err := tempo.Parse(rejected); err == nil {
		t.Errorf("Parse(%q): want a rejection (upstream forbids `<intrinsic> = nil`), got none", rejected)
	}
}
