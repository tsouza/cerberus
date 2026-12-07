package traceql

import (
	"testing"

	"github.com/tsouza/cerberus/test/property"
)

// testSpan is the compact per-span fixture shape these tests build
// datasets from. Mirrors gen/traceql.go's traceQLSpan, minus the
// timing fields the oracle doesn't read. resourceEnv / spanEnv are the
// scope-collision "environment" attribute at each scope; left as the
// zero value ("") for fixtures that don't exercise it — attrGetter reads
// a missing map key as "" too, so that's indistinguishable from an
// explicit empty value and matches no non-empty query literal.
type testSpan struct {
	trace, id, parent string
	service, cluster  string
	method            string
	name              string
	status            string
	durationMs        int64
	resourceEnv       string
	spanEnv           string
}

// buildDataset pivots testSpans into the property.Dataset shape
// gen/traceql.go's traceQLSpansToRecords produces: one typed
// property.SpanRecord per span (see evaluator.go's spanViews).
func buildDataset(spans ...testSpan) property.Dataset {
	records := make([]property.SpanRecord, 0, len(spans))
	for i, s := range spans {
		records = append(records, property.SpanRecord{
			TraceID:      s.trace,
			SpanID:       s.id,
			ParentSpanID: s.parent,
			Name:         s.name,
			ResourceAttributes: map[string]string{
				"service.name": s.service,
				"cluster":      s.cluster,
				"environment":  s.resourceEnv,
			},
			SpanAttributes: map[string]string{
				"http.method": s.method,
				"environment": s.spanEnv,
			},
			StatusCode:  s.status,
			DurationNs:  s.durationMs * nsPerMillisecond,
			TimestampMs: int64(i),
		})
	}
	return property.Dataset{Traces: &property.TracesModel{Spans: records}}
}

// fixtureDataset is the shared trace shape every shape test below
// evaluates queries against:
//
//	t1: r1(api, east, GET, Ok, 50ms) -> c1(web, east, POST, Error, 100ms) -> g1(batch, west, GET, Unset, 300ms)
//	t2: r2(api, west, GET, Ok, 10ms)
//
// A linear 3-deep chain in t1 plus a lone root in t2 exercises both
// structural operators (`>`, `>>`) and gives count()/avg|min|max|sum
// a multi-span trace to aggregate over.
func fixtureDataset() property.Dataset {
	return buildDataset(
		testSpan{trace: "t1", id: "s1", parent: "", service: "api", cluster: "east", method: "GET", name: "r1", status: "Ok", durationMs: 50},
		testSpan{trace: "t1", id: "s2", parent: "s1", service: "web", cluster: "east", method: "POST", name: "c1", status: "Error", durationMs: 100},
		testSpan{trace: "t1", id: "s3", parent: "s2", service: "batch", cluster: "west", method: "GET", name: "g1", status: "Unset", durationMs: 300},
		testSpan{trace: "t2", id: "s10", parent: "", service: "api", cluster: "west", method: "GET", name: "r2", status: "Ok", durationMs: 10},
	)
}

func evalQ(t *testing.T, q string) property.Outcome {
	t.Helper()
	return Evaluate(fixtureDataset(), property.Query{String: q, EvalTs: 0})
}

// TestEvaluate_Shapes covers one representative query per generator
// shape (test/property/gen/traceql.go's TraceQLQuery doc), asserting
// the exact row count against the fixtureDataset by hand-derived
// expectation. Every case here failed with a parse or evaluation error
// before this change — the recognizer only understood the bare
// selector and `| count()` shapes.
func TestEvaluate_Shapes(t *testing.T) {
	cases := []struct {
		name      string
		query     string
		wantCount int
	}{
		{"shape0_bare_selector", `{ resource.service.name = "api" }`, 2},            // r1, r2
		{"shape0_bare_selector_no_match", `{ resource.service.name = "cache" }`, 0}, // no span uses this service

		{"shape1_count_satisfied", `{ resource.cluster = "east" } | count() = 2`, 2}, // t1 has 2 east-cluster spans, both kept
		{"shape1_count_unsatisfied", `{ resource.cluster = "east" } | count() = 3`, 0},

		{"shape2_attr_beyond_service", `{ resource.cluster = "west" }`, 2}, // g1, r2

		{"shape3_span_attr", `{ span.http.method = "POST" }`, 1}, // c1

		{"shape4_duration_gt", `{ duration > 100ms }`, 1}, // g1 (300ms)
		{"shape4_duration_le", `{ duration <= 10ms }`, 1}, // r2 (10ms)

		{"shape5_status_eq", `{ status = ok }`, 2},      // r1, r2
		{"shape5_status_neq", `{ status != error }`, 3}, // r1, g1, r2

		{"shape6_name_match", `{ name = "c1" }`, 1},
		{"shape6_name_no_match", `{ name = "nonexistent-span-name" }`, 0},

		{"shape7_regex_match", `{ resource.service.name =~ "^a.*" }`, 2},   // api, api
		{"shape7_regex_negated", `{ resource.service.name !~ "^a.*" }`, 2}, // web, batch

		{"shape8_negation", `{ resource.service.name != "api" }`, 2}, // web, batch

		{"shape9_multi_condition_match", `{ resource.service.name = "api" && status = ok }`, 2},
		{"shape9_multi_condition_narrows", `{ resource.cluster = "east" && span.http.method = "POST" }`, 1}, // c1 only, not r1

		{"shape10_structural_child_match", `{ resource.service.name = "api" } > { resource.service.name = "web" }`, 1},      // c1's parent r1 is api
		{"shape10_structural_child_no_match", `{ resource.service.name = "batch" } > { resource.service.name = "api" }`, 0}, // roots have no matching parent

		{"shape11_structural_descendant_match", `{ resource.service.name = "api" } >> { resource.service.name = "batch" }`, 1}, // g1's ancestor r1 is api
		{"shape11_structural_descendant_excludes_self", `{ resource.service.name = "web" } >> { resource.service.name = "web" }`, 0},

		{"shape12_avg", `{ resource.cluster = "east" } | avg(duration) > 60ms`, 2}, // (50+100)/2=75 > 60: t1's r1 and c1
		{"shape12_avg_unsatisfied", `{ resource.cluster = "east" } | avg(duration) > 80ms`, 0},
		{"shape12_min", `{ resource.cluster = "east" } | min(duration) <= 50ms`, 2},
		{"shape12_max", `{ resource.cluster = "east" } | max(duration) >= 100ms`, 2},
		{"shape12_sum", `{ resource.cluster = "east" } | sum(duration) = 150ms`, 2},

		{"shape13_select", `{ resource.service.name = "api" } | select(span.http.method)`, 2}, // same row count as the bare selector
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := evalQ(t, tc.query)
			if out.Err != nil {
				t.Fatalf("query %q: unexpected error: %v", tc.query, out.Err)
			}
			if len(out.Rows) != tc.wantCount {
				t.Fatalf("query %q: row count = %d, want %d", tc.query, len(out.Rows), tc.wantCount)
			}
		})
	}
}

func TestEvaluate_StructuralRelationsExcludeOrphanChains(t *testing.T) {
	dataset := buildDataset(
		testSpan{trace: "rooted", id: "root", parent: "", service: "root", name: "root"},
		testSpan{trace: "rooted", id: "child", parent: "root", service: "child", name: "child"},
		testSpan{trace: "orphan", id: "orphan", parent: "00000000000000ff", service: "orphan", name: "orphan"},
		testSpan{trace: "orphan", id: "orphan-child", parent: "orphan", service: "orphan-child", name: "orphan-child"},
		testSpan{trace: "zero", id: "zero-root", parent: "0000000000000000", service: "zero-root", name: "zero-root"},
		testSpan{trace: "zero", id: "zero-child", parent: "zero-root", service: "zero-child", name: "zero-child"},
	)

	for _, tc := range []struct {
		name      string
		query     string
		wantCount int
	}{
		{"rooted_child_matches", `{ resource.service.name = "root" } > { resource.service.name = "child" }`, 1},
		{"orphan_child_does_not_match", `{ resource.service.name = "orphan" } > { resource.service.name = "orphan-child" }`, 0},
		{"orphan_descendant_does_not_match", `{ resource.service.name = "orphan" } >> { resource.service.name = "orphan-child" }`, 0},
		{"plain_filter_still_sees_orphan", `{ resource.service.name = "orphan" }`, 1},
		{"zero_parent_is_a_root", `{ resource.service.name = "zero-root" } > { resource.service.name = "zero-child" }`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := Evaluate(dataset, property.Query{String: tc.query})
			if out.Err != nil {
				t.Fatalf("query %q: unexpected error: %v", tc.query, out.Err)
			}
			if len(out.Rows) != tc.wantCount {
				t.Fatalf("query %q: row count = %d, want %d", tc.query, len(out.Rows), tc.wantCount)
			}
		})
	}
}

// TestEvaluate_BranchingTree is the deterministic proof that the oracle's
// ancestor traversal (evalBase) correctly discriminates a direct child, a
// grandchild, a reversed relation, and a sibling pair — the four claims
// gen/traceql.go's drawTraceQLBranchingTree doc lists — against the exact
// bounded branching-tree topology that generator draws:
//
//	root
//	├── childA
//	│   └── grandchild
//	└── childB
//
// Every "does NOT match" case below is the concrete counterexample a
// specific mutant would get wrong: collapsing `>` into `>>` would wrongly
// match root>grandchild; swapping parent/child would wrongly match
// childA>root; treating "shares a parent" as "is an ancestor of" would
// wrongly match either sibling pairing.
func TestEvaluate_BranchingTree(t *testing.T) {
	dataset := buildDataset(
		testSpan{trace: "tree", id: "root", parent: "", service: "root-svc", name: "root"},
		testSpan{trace: "tree", id: "childA", parent: "root", service: "childA-svc", name: "childA"},
		testSpan{trace: "tree", id: "childB", parent: "root", service: "childB-svc", name: "childB"},
		testSpan{trace: "tree", id: "grandchild", parent: "childA", service: "grandchild-svc", name: "grandchild"},
	)

	for _, tc := range []struct {
		name      string
		query     string
		wantCount int
	}{
		{"root_direct_child_childA_matches", `{ resource.service.name = "root-svc" } > { resource.service.name = "childA-svc" }`, 1},
		{"root_direct_child_childB_matches", `{ resource.service.name = "root-svc" } > { resource.service.name = "childB-svc" }`, 1},
		{"direct_child_mutant_root_grandchild_does_not_match", `{ resource.service.name = "root-svc" } > { resource.service.name = "grandchild-svc" }`, 0},
		{"descendant_root_grandchild_matches", `{ resource.service.name = "root-svc" } >> { resource.service.name = "grandchild-svc" }`, 1},
		{"reversed_relation_childA_root_does_not_match", `{ resource.service.name = "childA-svc" } > { resource.service.name = "root-svc" }`, 0},
		{"reversed_relation_descendant_childA_root_does_not_match", `{ resource.service.name = "childA-svc" } >> { resource.service.name = "root-svc" }`, 0},
		{"sibling_childA_childB_direct_child_does_not_match", `{ resource.service.name = "childA-svc" } > { resource.service.name = "childB-svc" }`, 0},
		{"sibling_childB_childA_direct_child_does_not_match", `{ resource.service.name = "childB-svc" } > { resource.service.name = "childA-svc" }`, 0},
		{"sibling_descendant_does_not_match", `{ resource.service.name = "childA-svc" } >> { resource.service.name = "childB-svc" }`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := Evaluate(dataset, property.Query{String: tc.query})
			if out.Err != nil {
				t.Fatalf("query %q: unexpected error: %v", tc.query, out.Err)
			}
			if len(out.Rows) != tc.wantCount {
				t.Fatalf("query %q: row count = %d, want %d", tc.query, len(out.Rows), tc.wantCount)
			}
		})
	}
}

// TestEvaluate_ScopeCollisionAttributes is the deterministic proof that
// resource.environment and span.environment — the same attribute key at
// two different scopes (gen/traceql.go's TraceQLScopeCollisionAttributeKey)
// — can never accidentally agree. The fixture stamps a value from each
// scope's pool on the SAME span (prod / canary) and a different pair on a
// second span (staging / shadow), so a scope mix-up (reading the
// span-scope map for a resource-scope query, or vice versa) would produce
// a row count this test does not expect.
func TestEvaluate_ScopeCollisionAttributes(t *testing.T) {
	dataset := buildDataset(
		testSpan{trace: "t", id: "s1", parent: "", service: "api", name: "s1", resourceEnv: "prod", spanEnv: "canary"},
		testSpan{trace: "t", id: "s2", parent: "", service: "api", name: "s2", resourceEnv: "staging", spanEnv: "shadow"},
	)

	for _, tc := range []struct {
		name      string
		query     string
		wantCount int
	}{
		{"resource_scope_matches_resource_value", `{ resource.environment = "prod" }`, 1},
		{"span_scope_matches_span_value", `{ span.environment = "canary" }`, 1},
		// "prod" only ever appears in the resource-scope pool: a
		// resource-value literal querying the span scope must find
		// nothing, not accidentally read the resource-scope map.
		{"span_scope_does_not_see_resource_only_value", `{ span.environment = "prod" }`, 0},
		// "canary" only ever appears in the span-scope pool: symmetric
		// check in the other direction.
		{"resource_scope_does_not_see_span_only_value", `{ resource.environment = "canary" }`, 0},
		// Both scopes true on the SAME span: the conjunction must AND
		// across scopes, not collapse to a single map lookup.
		{"conjunction_requires_both_scopes_on_same_span", `{ resource.environment = "prod" && span.environment = "canary" }`, 1},
		// Resource-true / span-false pairing on s1: the conjunction must
		// still fail even though one half matches.
		{"conjunction_fails_when_span_half_disagrees", `{ resource.environment = "prod" && span.environment = "shadow" }`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := Evaluate(dataset, property.Query{String: tc.query})
			if out.Err != nil {
				t.Fatalf("query %q: unexpected error: %v", tc.query, out.Err)
			}
			if len(out.Rows) != tc.wantCount {
				t.Fatalf("query %q: row count = %d, want %d", tc.query, len(out.Rows), tc.wantCount)
			}
		})
	}
}

// TestEvaluate_RegexIsFullyAnchored pins the semantics the TraceQL
// property test drifted on: `=~` / `!~` are fully-anchored matches,
// not substring searches.
//
// The counterexample rapid shrunk to (seed 5609448711362248639) was
// `{ resource.service.name =~ "a.*" }` against a lone span whose
// service is `batch`. An unanchored Go `regexp.MatchString` finds
// `atch` at offset 1 and reports a match; Tempo does not, because
// `pkg/traceql/ast_execute.go` routes every regex comparison through
// `pkg/regexp.NewRegexp` → `labels.NewFastRegexMatcher` →
// `regexp.Compile("^(?s:" + pattern + ")$")`. Cerberus agreed with
// Tempo and the oracle was the wrong side.
//
// The `!~` half is asserted alongside because a negation that inherits
// an over-broad matcher fails in the opposite direction — it drops
// spans it should keep — and would not be caught by the `=~` case.
func TestEvaluate_RegexIsFullyAnchored(t *testing.T) {
	// fixtureDataset services: api (r1), web (c1), batch (g1), api (r2).
	for _, tc := range []struct {
		name      string
		query     string
		wantCount int
	}{
		// The shrunk counterexample: `a.*` is a prefix match, so it
		// selects both `api` spans and neither `web` nor `batch` —
		// unanchored it would additionally match `batch` ("atch").
		{"prefix_excludes_infix_match", `{ resource.service.name =~ "a.*" }`, 2},
		{"negated_prefix_keeps_infix_match", `{ resource.service.name !~ "a.*" }`, 2},
		// A bare literal is an exact match, not a substring probe:
		// unanchored, `pi` would match both `api` spans.
		{"literal_is_not_a_substring_probe", `{ resource.service.name =~ "pi" }`, 0},
		{"negated_literal_is_not_a_substring_probe", `{ resource.service.name !~ "pi" }`, 4},
		// Alternation must bind as a whole-value choice: the
		// non-capturing group in the wrap is what stops `^web|batc`
		// parsing as (`^web`) or (`batc` at any offset).
		{"alternation_binds_whole_value", `{ resource.service.name =~ "web|batc" }`, 1},
		// A user-supplied anchor nests without conflicting.
		{"user_supplied_anchors_nest", `{ resource.service.name =~ "^web$" }`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := evalQ(t, tc.query)
			if out.Err != nil {
				t.Fatalf("query %q: unexpected error: %v", tc.query, out.Err)
			}
			if len(out.Rows) != tc.wantCount {
				t.Fatalf("query %q: row count = %d, want %d", tc.query, len(out.Rows), tc.wantCount)
			}
		})
	}
}

// traceIDMultiset counts rows by TraceID, mirroring
// property.CompareTraceIdentityOutcomes's own counting so a test here can
// assert the exact projection the comparator will see.
func traceIDMultiset(rows []property.OutcomeRow) map[string]int {
	out := map[string]int{}
	for _, r := range rows {
		out[r.TraceID]++
	}
	return out
}

// TestEvaluate_RowsCarryTraceIdentity pins the two distinct row shapes
// Evaluate's doc describes: a selector shape emits one row per matching
// SPAN (so a trace contributing two matching spans counts twice), and a
// trace-scoped aggregate pipeline emits exactly one row per matching
// TRACE. Every row's TraceID must also be non-empty — an empty one would
// fail property.CompareTraceIdentityOutcomes closed as a comparator-usage
// bug (see CompareTraceIdentityOutcomes's doc), so a regression here would
// have broken the property test in a much less legible way than this
// direct assertion does.
func TestEvaluate_RowsCarryTraceIdentity(t *testing.T) {
	// fixtureDataset: t1 has r1(api,east)->c1(web,east)->g1(batch,west);
	// t2 has r2(api,west) alone. Both east-cluster spans (r1, c1) live on
	// t1, so a selector on cluster=east must emit TWO t1 rows, not one.
	t.Run("selector shape multiset-counts one row per matching span", func(t *testing.T) {
		out := evalQ(t, `{ resource.cluster = "east" }`)
		if out.Err != nil {
			t.Fatalf("unexpected error: %v", out.Err)
		}
		want := map[string]int{"t1": 2}
		if got := traceIDMultiset(out.Rows); !mapsEqual(got, want) {
			t.Fatalf("TraceID multiset = %v, want %v", got, want)
		}
	})

	// select() shares the selector branch, so it must carry the identical
	// per-span TraceID multiset — never its own, weaker projection.
	t.Run("select() carries the same multiset as its bare selector", func(t *testing.T) {
		out := evalQ(t, `{ resource.cluster = "east" } | select(span.http.method)`)
		if out.Err != nil {
			t.Fatalf("unexpected error: %v", out.Err)
		}
		want := map[string]int{"t1": 2}
		if got := traceIDMultiset(out.Rows); !mapsEqual(got, want) {
			t.Fatalf("TraceID multiset = %v, want %v", got, want)
		}
	})

	// count() is trace-scoped: t1's 2 east-cluster spans satisfy
	// `count() = 2`, so the pipeline keeps t1's spanset whole: one row per
	// kept span (r1 = s1, c1 = s2), each carrying its own span id.
	t.Run("aggregate pipeline emits the spans of each satisfying trace", func(t *testing.T) {
		out := evalQ(t, `{ resource.cluster = "east" } | count() = 2`)
		if out.Err != nil {
			t.Fatalf("unexpected error: %v", out.Err)
		}
		want := map[string]int{"t1": 2}
		if got := traceIDMultiset(out.Rows); !mapsEqual(got, want) {
			t.Fatalf("TraceID multiset = %v, want %v", got, want)
		}
		spans := map[string]bool{}
		for _, row := range out.Rows {
			spans[row.SpanID] = true
		}
		if !spans["s1"] || !spans["s2"] || len(spans) != 2 {
			t.Fatalf("span ids = %v, want s1 and s2", spans)
		}
	})

	t.Run("no row ever carries an empty TraceID", func(t *testing.T) {
		for _, q := range []string{
			`{ resource.service.name = "api" }`,
			`{ resource.service.name = "api" } | count() >= 1`,
			`{ resource.service.name = "api" } | avg(duration) > 0ms`,
			`{ resource.service.name = "api" } | select(span.http.method)`,
		} {
			out := evalQ(t, q)
			if out.Err != nil {
				t.Fatalf("query %q: unexpected error: %v", q, out.Err)
			}
			for i, row := range out.Rows {
				if row.TraceID == "" {
					t.Fatalf("query %q: row[%d] has an empty TraceID", q, i)
				}
			}
		}
	})
}

func mapsEqual(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// TestEvaluate_ParseErrors asserts the recognizer rejects shapes
// outside the generator's accept-set rather than silently
// misevaluating them.
func TestEvaluate_ParseErrors(t *testing.T) {
	for _, q := range []string{
		"not a traceql query at all",
		`{ resource.service.name = "api" `,              // unbalanced brace
		`{ span.unknown.attr = "x" }`,                   // attribute path outside the generator's pool
		`{ resource.service.name = "api" } | avg() > 1`, // avg() needs an argument
	} {
		out := evalQ(t, q)
		if out.Err == nil {
			t.Fatalf("query %q: expected a parse error, got rows=%d", q, len(out.Rows))
		}
	}
}
