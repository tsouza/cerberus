package traceql

import (
	"context"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
	tempo "github.com/tsouza/cerberus/internal/traceql/ast"
)

// TestWithFetchedSpans pins the spanset filters withFetchedSpans evaluates:
// each first-pass filter restricted to the spans reference Tempo's fetch
// layer returns for the whole query, rendered as TraceQL.
func TestWithFetchedSpans(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ query, want string }{
		// Both fields are read with no predicate, an intrinsic and a
		// dedicated column, so every span is fetched and the negation is
		// evaluated (#4311).
		{`{ !(name = resource.service.name) }`, `{ !(name = resource.service.name) }`},
		{`{ !(rootName = name) }`, `{ !(rootName = name) }`},
		// A negation fetches its operand's spans and rejects each of them.
		{`{ !(name = "x") }`, `{ false }`},
		{`{ !(duration > 1ms) }`, `{ false }`},
		{`{ !(!(!(kind = server))) }`, `{ false }`},
		{`{ !(kind = server && span.foo = "x") }`, `{ false }`},
		{`{ !(kind = server || span.foo = "x") }`, `{ false }`},
		{`{ resource.service.name = "checkout" && !(kind = server) }`, `{ false }`},
		{`{ kind = client && !(status = error) }`, `{ false }`},
		// Two conditions on one field are read together: the client spans
		// satisfy the fetch layer and the filter keeps them.
		{`{ kind = client && !(kind = server) }`, `{ (kind = client) && !(kind = server) }`},
		// An OR fetches the spans of any condition; a span-free operand
		// fetches none of its own (#4402).
		{
			`{ (kind = server && status = error) || true }`,
			"{ ((kind = server) || (status = error)) && (((kind = server) && (status = error)) || true) }",
		},
		{
			`{ (kind = server && status = error) || !("a" = "b") }`,
			"{ ((kind = server) || (status = error)) && (((kind = server) && (status = error)) || !(`a` = `b`)) }",
		},
		{`{ !(kind = client) || true }`, `{ (kind = client) && (!(kind = client) || true) }`},
		{
			`{ resource.service.name = "checkout" || !("test" = "other") } && { kind = server }`,
			"({ ((resource.service.name = `checkout`) || (kind = server)) && ((resource.service.name = `checkout`) || !(`test` = `other`)) }) && ({ kind = server })",
		},
		// A trace-level condition beside an OR filters no span.
		{`{ traceDuration > 1000s || !("a" = "b") }`, "{ (traceDuration > 16m40s) || !(`a` = `b`) }"},
		// A literal on the left keeps its operator (#4406).
		{`{ "2" < span.child.index }`, `{ false }`},
		{`{ 0 > nestedSetParent }`, `{ false }`},
		{`{ 1s < traceDuration }`, `{ false }`},
		{`{ "2" < span.child.index || true }`, "{ (span.child.index < `2`) && ((`2` < span.child.index) || true) }"},
		{`{ span.child.index > "2" }`, "{ span.child.index > `2` }"},
		{`{ "x" = span.foo }`, "{ `x` = span.foo }"},
		// A literal on the left of an OR leaves AllConditions set.
		{
			`{ true || (kind = server && status = error) }`,
			"{ (kind = server) && ((status = error) && (true || ((kind = server) && (status = error)))) }",
		},
		// The filter already requires what the fetch layer does.
		{`{ kind = server }`, `{ kind = server }`},
		{`{ kind = server && status = error }`, `{ (kind = server) && (status = error) }`},
		{`{ kind = server } && { status = error }`, `({ kind = server }) && ({ status = error })`},
		{`{ span.a + span.b > 10 }`, `{ (span.a + span.b) > 10 }`},
		{`{ !(!(kind = server)) }`, `{ !!(kind = server) }`},
		// A negated comparison of two attributes fetches the spans that
		// carry both.
		{`{ !(span.a = span.b) }`, `{ span.a != nil && (span.b != nil && !(span.a = span.b)) }`},
		// An unscoped attribute clears AllConditions.
		{`{ .foo = "x" && !(kind = server) }`, "{ (.foo = `x`) && !(kind = server) }"},
		// A structural relation reads a nested-set intrinsic with no
		// predicate, so every span is fetched.
		{`{ kind = server } >> { !(status = error) }`, `({ kind = server }) >> ({ !(status = error) })`},
		// A by() attribute is read with no predicate, beside the filter's.
		{`{ !(kind = server) } | by(span.foo)`, `{ ((kind = server) || span.foo != nil) && !(kind = server) } | by(span.foo)`},
		// A span-free filter that the parser folds to true reads the span
		// start time, which every span satisfies; one folded to false
		// reads nothing.
		{`{ true } && { kind = server }`, `({ true }) && ({ kind = server })`},
		{`{ false } || { !(kind = server) }`, `({ (kind = server) && false }) || ({ false })`},
		// Attributes outside a dedicated column are read from their scope's
		// shared columns, each tested against every predicate of the scope:
		// a span carrying span.kind with a value matching `.+` is fetched.
		{
			`{ span.child.index =~ ".+" && !(span.kind = "SPAN_KIND_SERVER") }`,
			"{ ((span.kind =~ `.+`) || (span.kind = `SPAN_KIND_SERVER`)) && ((span.child.index =~ `.+`) && !(span.kind = `SPAN_KIND_SERVER`)) }",
		},
		{`{ span.a != nil && !(span.b = "y") }`, "{ span.b != nil && (span.a != nil && !(span.b = `y`)) }"},
		{
			`{ span.a > 1 && span.a < 10 && !(span.b = 1) }`,
			"{ (((span.b > 1) || (span.b < 10)) || (span.b = 1)) && (((span.a > 1) && (span.a < 10)) && !(span.b = 1)) }",
		},
		{
			`{ !(span.child.index = "0" || span.kind = "1") }`,
			"{ ((((span.child.index = `0`) || (span.child.index = `1`)) || (span.kind = `0`)) || (span.kind = `1`)) && !((span.child.index = `0`) || (span.kind = `1`)) }",
		},
		{`{ span.a = "x" && !(span.a = "y") }`, "{ (span.a = `x`) && !(span.a = `y`) }"},
		{`{ resource.service.name = "a" && !(span.foo = "b") }`, `{ false }`},
		{`{ event.foo = "x" && !(kind = server) }`, `{ false }`},
		{`{ instrumentation.foo = "x" && !(kind = server) }`, `{ false }`},
		// A trace id, like any trace-level intrinsic, filters no span when
		// AllConditions is cleared.
		{`{ trace:id = "abc" || true }`, "{ (trace:id = `abc`) || true }"},
		// A span-free filter the parser folds to false adds no condition.
		{`{ 2 < 1 } || { !(span.x = 1) }`, `({ (span.x = 1) && (2 < 1) }) || ({ false })`},
		// A dedicated column read with no predicate is satisfied by every span.
		{`{ !(kind = server) } | by(span.server.port)`, `{ !(kind = server) } | by(span.server.port)`},
		// Stages after the filter: an aggregate clears AllConditions.
		{`{ !(kind = server) } | count() > 1`, `{ false } | (count()) > 1`},
		{`{ !(kind = server) } | coalesce()`, `{ false } | coalesce()`},
		{`{ !(kind = server) } | select(span.foo) | by(span.foo)`, `{ false } | select(span.foo) | by(span.foo)`},
		{`{ kind = server } > { !(kind = client) }`, `({ kind = server }) > ({ !(kind = client) })`},
		{`{ kind = server || true } | rate() by (span.foo)`, `{ (kind = server) && ((kind = server) || true) }`},
		// A metrics query whose request reads intrinsics only is answered
		// from the fetched spans, the filter unevaluated.
		{`{ !(status = error) } | rate()`, `{ status = error }`},
		{`{ kind = client && !(status = error) } | rate()`, `{ (kind = client) && (status = error) }`},
		{`{ 2ms < duration } | rate()`, `{ duration < 2ms }`},
		{`{ rootName = name } | count_over_time()`, `{ true }`},
		// Otherwise the filter is evaluated over the fetched spans.
		{`{ span.foo = "x" && !(kind = server) } | rate()`, `{ false }`},
		{`{ !(span.foo = "x") } | rate()`, `{ false }`},
		{`{ !(status = error) } | compare({ kind = server })`, `{ false }`},
		// A field read with no predicate is satisfied by every span, whatever
		// else reads it, and the fields after it are still read.
		{`{ name = span.x && !(name = "a") }`, "{ (name = span.x) && !(name = `a`) }"},
		{`{ name = span.x && !(kind = server) }`, `{ false }`},
		// An absence test is read apart from its scope's shared columns.
		{`{ span.a = nil && span.b = "x" }`, "{ span.a = nil && (span.b = `x`) }"},
		{`{ span.a = nil && !(span.b = "x") }`, `{ false }`},
		// A comparison reading an attribute, through arithmetic or a unary
		// minus, selects only spans that carry it.
		{`{ -span.a > 1 && !(span.b = "y") }`, "{ span.b != nil && ((-span.a > 1) && !(span.b = `y`)) }"},
		{`{ -.a > 1 }`, `{ -.a > 1 }`},
		{`{ .a + .b > 1 }`, `{ (.a + .b) > 1 }`},
		{`{ .a = "x" }`, "{ .a = `x` }"},
		// A span-free filter the parser folds to true, as staticBool cannot
		// tell, reads the span start time, which every span satisfies; so
		// does one beside an attribute read with no predicate, or an
		// intrinsic read with one.
		{`{ 1 + 1 = 2 } && { !(kind = server) }`, `({ (1 + 1) = 2 }) && ({ !(kind = server) })`},
		{`{ span.a = span.b } && { true }`, `({ span.a = span.b }) && ({ true })`},
		{`{ kind = server } && { true }`, `({ kind = server }) && ({ true })`},
		// A metrics query whose request reads one field twice, an unscoped
		// attribute, or a non-intrinsic field evaluates its filter.
		{`{ kind = server && kind = client } | rate()`, `{ (kind = server) && (kind = client) }`},
		{`{ !(.foo = "x") } | rate()`, "{ ((span.foo = `x`) || (resource.foo = `x`)) && !(.foo = `x`) }"},
		{`{ !(kind = server) } | rate() by (span.foo)`, `{ false }`},
		// A filter after select() is evaluated in the second pass.
		{`{ kind = server } | select(span.foo) | { !(kind = client) }`, `{ kind = server } | select(span.foo) | { !(kind = client) }`},
	} {
		expr, err := tempo.Parse(tc.query)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.query, err)
		}
		if got := withFetchedSpans(expr, expr.Pipeline).String(); got != tc.want {
			t.Errorf("withFetchedSpans(%s)\n got: %s\nwant: %s", tc.query, got, tc.want)
		}
	}
}

// TestTagValuesFilterLowersUnfetched pins that the `q` filter of a
// tag-values request lowers without the fetch layer's restriction: Tempo
// narrows tag values by the query's condition groups, not by fetching spans.
func TestTagValuesFilterLowersUnfetched(t *testing.T) {
	t.Parallel()
	expr, err := tempo.Parse(`{ kind = client && !(status = error) }`)
	if err != nil {
		t.Fatal(err)
	}
	s := schema.DefaultOTelTraces()
	for _, tc := range []struct {
		ctx          context.Context
		wantConstant bool
	}{
		{context.Background(), true},
		{WithTagValuesFilter(context.Background()), false},
	} {
		plan, err := Lower(tc.ctx, expr, s)
		if err != nil {
			t.Fatal(err)
		}
		var f *chplan.Filter
		chplan.Walk(plan, func(n chplan.Node) bool {
			if filter, ok := n.(*chplan.Filter); ok && f == nil {
				f = filter
			}
			return f == nil
		})
		if f == nil {
			t.Fatalf("Lower: no Filter in %T", plan)
		}
		if _, constant := f.Predicate.(*chplan.LitBool); constant != tc.wantConstant {
			t.Errorf("tag-values filter %v: predicate %#v, want a constant %v", tc.ctx != context.Background(), f.Predicate, tc.wantConstant)
		}
	}
}

// distinctAttributeSum is #4697's query, `{ .x0 + .x1 + … > 0 }`: a sum of
// reads of n+1 distinct attributes, unscoped or of scope, compared with 0.
func distinctAttributeSum(scope string, n int) string {
	var b strings.Builder
	b.WriteString("{ " + scope + ".x0")
	for i := 1; i <= n; i++ {
		b.WriteString(" + " + scope + ".x" + strconv.Itoa(i))
	}
	b.WriteString(" > 0 }")
	return b.String()
}

// TestFetchConditionCollectionIsLinear pins #4697: collecting a query's fetch
// conditions, and restricting its filters and its span attributes to them,
// costs allocations linear in the number of distinct attributes it reads.
// Comparing each condition, by its rendered text, with every condition
// before it, and each filter operand, rendered again, with every part of
// every restriction group, made it quadratic.
//
// The sums are #4697's, of unscoped attributes, which clear AllConditions
// and restrict to one group, and its spelling with span attributes, which
// keep it and restrict to a group per attribute. Each pair is a sum and one
// about twice as long. The parser, as Tempo's, reads a sum this long with
// some of its operands missing, so the pairs are lengths it reads with
// about twice the conditions.
func TestFetchConditionCollectionIsLinear(t *testing.T) {
	for _, pair := range []struct {
		scope         string
		short, double int
	}{
		{"", 4800, 9000},
		{"span", 1200, 2400},
	} {
		cost := func(n int) (allocs float64, conditions int) {
			expr, err := tempo.Parse(distinctAttributeSum(pair.scope, n))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			return testing.AllocsPerRun(1, func() {
				if _, _, err := LowerSearch(context.Background(), expr, schema.DefaultOTelTraces()); err != nil {
					t.Fatalf("LowerSearch: %v", err)
				}
			}), len(expr.FetchRequest().Conditions)
		}
		short, shortConds := cost(pair.short)
		double, doubleConds := cost(pair.double)
		perCondition := (double / float64(doubleConds)) / (short / float64(shortConds))
		if perCondition > fetchConditionGrowthCeiling {
			t.Errorf("%q: lowering allocates %.0f times over %d conditions and %.0f over %d: %.2fx per condition, past %.1fx",
				pair.scope, short, shortConds, double, doubleConds, perCondition, fetchConditionGrowthCeiling)
		}
	}
}

// fetchConditionGrowthCeiling is the most the allocations per condition may
// grow when the conditions double, with room for the allocator's rounding: a
// cost linear in them stays flat per condition, and a quadratic one doubles.
const fetchConditionGrowthCeiling = 1.5

// TestDistinctComparisonsLowerLinearly pins #4756: lowering a filter of n
// comparisons of distinct span, resource, event or link attributes, with
// one value or a distinct value each, costs allocations and time linear in
// n. Building the restriction's group of each attribute of a scope, by each
// of the scope's predicates, deduplicated by rendered text, and restricting
// the filter to every group, each group checked against every comparison,
// made it quadratic.
func TestDistinctComparisonsLowerLinearly(t *testing.T) {
	for _, scope := range []string{"span", "resource", "event", "link"} {
		for _, distinct := range []bool{false, true} {
			assertLowersLinearly(t, scope+" comparisons, distinct values "+strconv.FormatBool(distinct), func(n int) []string {
				conds := make([]string, n)
				for i := range conds {
					value := "v"
					if distinct {
						value += strconv.Itoa(i)
					}
					conds[i] = scope + ".a" + strconv.Itoa(i) + " = " + strconv.Quote(value)
				}
				return append(append([]string{"{"}, strings.Join(conds, " && ")), "}")
			})
		}
	}
}

// TestDistinctFilterChainLowersLinearly pins #4758: lowering a chain of n
// distinct spanset filters, `{ duration > 0 } OP { duration > 1 } OP …`,
// joined by && or ||, costs allocations and time linear in n. Restricting
// each filter indexed every part of the restriction's group again, a part
// per filter.
func TestDistinctFilterChainLowersLinearly(t *testing.T) {
	for _, op := range []string{"&&", "||"} {
		assertLowersLinearly(t, op+" chain", func(n int) []string {
			filters := make([]string, n)
			for i := range filters {
				filters[i] = "{ duration > " + strconv.Itoa(i) + " }"
			}
			return []string{strings.Join(filters, " "+op+" ")}
		})
	}
}

// Lowering heights the linearity tests compare, the tall one
// linearGrowthFactor times the short one.
const (
	linearShortHeight  = 500
	linearGrowthFactor = 4
)

// linearAllocationCeiling and linearTimeCeiling are the most a lowering's
// allocations and its time per condition may grow from the short height to
// the tall one. A cost linear in the conditions keeps its allocations flat,
// with room for the allocator's rounding, and its time within about twice,
// what a larger working set costs each condition in the processor's caches;
// a quadratic one grows both linearGrowthFactor times.
const (
	linearAllocationCeiling = 1.5
	linearTimeCeiling       = 3
)

// linearTimingRuns is how many times each height is lowered for its time,
// alternating heights; the fastest run of each is compared, which a busy
// host slows least.
const linearTimingRuns = 5

// assertLowersLinearly lowers, with a search window, the query whose
// whitespace-separated pieces query returns for a height, at
// linearShortHeight and linearGrowthFactor times it, and fails when its
// allocations or its fastest time per fetch condition grow past
// linearAllocationCeiling or linearTimeCeiling.
func assertLowersLinearly(t *testing.T, name string, query func(n int) []string) {
	t.Helper()
	start := time.Unix(1782571392, 0)
	ctx := WithSearchWindow(WithSearchTraceLimit(context.Background(), 20), start, start.Add(30*time.Minute))
	type height struct {
		expr       *tempo.RootExpr
		conditions int
		allocs     float64
		fastest    time.Duration
	}
	lower := func(h *height) {
		if _, err := Lower(ctx, h.expr, schema.DefaultOTelTraces()); err != nil {
			t.Fatalf("%s: Lower: %v", name, err)
		}
	}
	heights := make([]*height, 2)
	for i, n := range []int{linearShortHeight, linearShortHeight * linearGrowthFactor} {
		expr, err := tempo.Parse(chunkAligned(query(n)))
		if err != nil {
			t.Fatalf("%s: Parse: %v", name, err)
		}
		h := &height{expr: expr, conditions: len(expr.FetchRequest().Conditions)}
		if h.conditions != n {
			t.Fatalf("%s: %d conditions at height %d", name, h.conditions, n)
		}
		h.allocs = testing.AllocsPerRun(1, func() { lower(h) })
		heights[i] = h
	}
	// The collector's share of a run grows with the heap the taller height
	// keeps; it is off while the runs are timed.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	for range linearTimingRuns {
		runtime.GC()
		for _, h := range heights {
			began := time.Now()
			lower(h)
			if d := time.Since(began); h.fastest == 0 || d < h.fastest {
				h.fastest = d
			}
		}
	}
	short, tall := heights[0], heights[1]
	perCondition := func(short, tall float64) float64 {
		return (tall / float64(heights[1].conditions)) / (short / float64(heights[0].conditions))
	}
	allocs := perCondition(short.allocs, tall.allocs)
	took := perCondition(float64(short.fastest), float64(tall.fastest))
	t.Logf("%s: %.0f allocations and %v over %d conditions, %.0f and %v over %d", name, short.allocs, short.fastest, short.conditions, tall.allocs, tall.fastest, tall.conditions)
	if allocs > linearAllocationCeiling {
		t.Errorf("%s: lowering allocates %.0f times over %d conditions and %.0f over %d: %.2fx per condition, past %vx",
			name, short.allocs, short.conditions, tall.allocs, tall.conditions, allocs, linearAllocationCeiling)
	}
	if took > linearTimeCeiling {
		t.Errorf("%s: lowering takes %v over %d conditions and %v over %d: %.2fx per condition, past %vx",
			name, short.fastest, short.conditions, tall.fastest, tall.conditions, took, linearTimeCeiling)
	}
}

// lexerChunkBytes is the size of the parser's scanner's read buffer
// (text/scanner).
const lexerChunkBytes = 1024

// chunkAligned joins the pieces of a query with spaces, padded so that each
// lexerChunkBytes boundary of the text falls between two spaces: the
// parser, as Tempo's, looks ahead past its scanner's buffer by reading the
// next chunk from a copy of the scanner, which the scanner then never sees.
func chunkAligned(pieces []string) string {
	const chunk = lexerChunkBytes
	var b strings.Builder
	for _, piece := range pieces {
		for tok := range strings.FieldsSeq(piece) {
			if b.Len()/chunk != (b.Len()+len(tok)+1)/chunk {
				for b.Len()%chunk != 0 {
					b.WriteByte(' ')
				}
				b.WriteByte(' ')
			}
			b.WriteString(tok)
			b.WriteByte(' ')
		}
	}
	return b.String()
}
