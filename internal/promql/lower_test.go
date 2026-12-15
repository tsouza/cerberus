package promql_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/test/spec"
)

var fixtureDir = filepath.Join("..", "..", "test", "spec", "promql")

// TestLower walks every *.txtar fixture under test/spec/promql/, parses the
// PromQL in `query.promql`, lowers it to a chplan, emits SQL, and asserts
// the `sql` + `args` sections match what's recorded.
//
// To add a new case: create test/spec/promql/<name>.txtar with a
// `-- query.promql --` section, then run
// `just update-golden solver promql cardinality`. A PromQL fixture also feeds
// the routing baseline (from its `-- query.promql --`) and the cardinality
// baseline (from its `-- sql --`), and the recipe refuses to start on a shard
// set that would leave either behind.
func TestLower(t *testing.T) {
	t.Parallel()

	// Every statement the walk renders passes under chsql's render-time
	// precedence guard; a fixture that renders an operand ClickHouse would
	// re-associate fails the walk even though its golden matched (the golden
	// would have recorded the re-association). The report runs from Cleanup so
	// it sees every subtest, parallel or not.
	report := chsql.InstallPrecedenceGuard()
	t.Cleanup(func() {
		if violations := report(); len(violations) > 0 {
			t.Errorf("%d operand(s) ClickHouse would re-associate:\n%s", len(violations), strings.Join(violations, "\n"))
		}
	})

	s := spec.FixtureMetrics()
	p := parser.NewParser(parser.Options{EnableExperimentalFunctions: true})

	// Fixed start/end used when a fixture's query contains `@ start()`
	// or `@ end()`. Picking small Unix-epoch values keeps the generated
	// SQL literals short and deterministic.
	const (
		fixtureStartUnix = int64(100)
		fixtureEndUnix   = int64(500)
	)
	start := time.Unix(fixtureStartUnix, 0).UTC()
	end := time.Unix(fixtureEndUnix, 0).UTC()

	// Every other fixture uses a deterministic instant-eval anchor
	// just after the seed timestamps (the round-trip fixtures all use
	// `toDateTime64('2026-01-01 00:00:00', 9)`). One second after that
	// keeps the seed inside the 5-minute LWR staleness window the
	// instant-selector lowering applies. This is what gets passed to
	// LowerAt as both start and end — instant queries have
	// start == end == eval_ts.
	instantEval := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)

	// Deterministic range-mode anchor used by fixtures that opt into the
	// `range_step` section. The window `[2026-01-01 00:00:00, 00:05:00]`
	// keeps the SQL literals short and the step grid deterministic.
	rangeStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rangeEnd := rangeStart.Add(5 * time.Minute)

	// rangeWindow is the [start, end] a `range_step:` fixture lowers over: the
	// deterministic window above, or — when the fixture also carries a
	// `range_one_instant:` section (body ignored) — the range of the one
	// instant rangeEnd, a query_range request whose start is its end.
	rangeWindow := func(c *spec.Case) (time.Time, time.Time) {
		if hasSection(c, "range_one_instant") {
			return rangeEnd, rangeEnd
		}
		return rangeStart, rangeEnd
	}

	// The slice of the corpus this PROCESS owns. With SPEC_SHARD_INDEX /
	// SPEC_SHARD_COUNT unset — a hand-typed `go test ./internal/promql/`, or
	// `just update-golden promql`, whose TestLower generator declares no
	// fan-out because it writes the `-- sql --` that the round-trip generator
	// then executes — that slice is the whole corpus and this walks exactly
	// what it always did.
	//
	// CI's `roundtrip (promql)` leg DOES set the pair, because under the
	// `chdb` tag this walk additionally executes every fixture's post-optimizer
	// SQL (RunRoundTripSQL) and answers the parity-enrolled ones with a real
	// Prometheus engine (RunParity) — the single longest chDB-executing walk
	// in the repo, and one that grows with every fixture added. Spreading it
	// over several PROCESSES is the only parallelism it can take: the subtests
	// share chdb-go's package-level session singleton, which spec.OpenChDB
	// isolates fixtures against by switching DATABASE rather than by tearing
	// down, so a t.Parallel() here would race two goroutines against those
	// CREATE/USE/DROP DATABASE statements. See spec.WalkShard's doc comment.
	shard, err := spec.ShardFromEnv()
	if err != nil {
		t.Fatalf("lowering corpus shard: %v", err)
	}

	spec.WalkShard(t, fixtureDir, shard, func(t *testing.T, c *spec.Case) {
		// Fixtures prefixed `exemplars_` are owned by the chsql
		// exemplars emitter harness under
		// internal/chsql/query_exemplars_spec_test.go — they record
		// the layer-2a SQL snapshot for the Prom
		// /api/v1/query_exemplars endpoint, which does NOT flow
		// through promql.Lower. This harness's job for them is to
		// assert the ownership boundary itself, not to no-op: such a
		// fixture must carry no `query.promql` section (one would be
		// lowered by nobody) and must carry the `sql` snapshot its
		// owner records.
		if strings.HasPrefix(c.Name, "exemplars_") {
			if _, has := c.Section("query.promql"); has {
				t.Fatalf("fixture %s: an exemplars_ fixture belongs to the chsql exemplars harness and must not carry a query.promql section", c.Name)
			}
			if _, has := c.Section("sql"); !has {
				t.Fatalf("fixture %s: an exemplars_ fixture must carry the sql snapshot internal/chsql/query_exemplars_spec_test.go records", c.Name)
			}
			return
		}
		query, ok := c.Section("query.promql")
		if !ok {
			t.Fatalf("fixture %s missing 'query.promql' section", c.Name)
		}
		query = strings.TrimSpace(query)
		if hasSection(c, "range_one_instant") && !hasSection(c, "range_step") {
			t.Fatalf("fixture %s: a range_one_instant section needs the range_step section its range steps by", c.Name)
		}

		expr, err := p.ParseExpr(query)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", query, err)
		}
		// Fixtures that exercise `@ start()` / `@ end()` need the
		// special fixed range; every other fixture lowers with the
		// deterministic instant-eval anchor so the LWR staleness
		// predicate produces stable SQL literals.
		//
		// A `range_step:` section opts the fixture into range mode: the
		// section value is a duration parsed by time.ParseDuration, and
		// the lowering uses LowerAtRange with the deterministic
		// rangeStart/rangeEnd window. A fixture with no `range_step:` but
		// carrying one of [nativeStrategies]' own marker sections
		// (hasAnyNativeStrategyMarker) instead lowers instant-mode through
		// LowerAtRangeOpts with a zero step — the ONLY way to reach an
		// instant-only strategy (one whose RangeLowerers field a
		// production call site only ever populates for anchor==nil, e.g.
		// ExpHistogramMerge) from this harness at all. This is the fixture-side mechanism
		// for exercising query_range lowerings (histogram_quantile per-
		// step anchor, etc.) without requiring per-test Go scaffolding.
		// A `metadata_label_values:` section (body = the Prom label whose
		// values the endpoint wants) or a `metadata_label_names:` section
		// (body ignored) opts the fixture into a match[]-driven metadata
		// CATALOG lowering over the fixed [start,end] window, the shape
		// /api/v1/label/<name>/values and /api/v1/labels emit. A
		// `resource_labels:` section (one OTel resource-attribute key per
		// line) overrides the schema's resource-promotion allowlist so a
		// fixture can pin how a closed key set is resolved. A `le_index:`
		// section (one metrics table per line) names the tables the
		// stored-`le` index serves (schema.LeIndex); without it the index
		// serves none.
		fixtureSchema := s
		if rl, ok := c.Section("resource_labels"); ok {
			fixtureSchema.PromResourceLabels = nonEmptyLines(rl)
		}
		if served, ok := c.Section("le_index"); ok {
			fixtureSchema.LeIndex = &schema.LeIndex{}
			fixtureSchema.LeIndex.Store(nonEmptyLines(served), nil)
		}
		var plan chplan.Node
		switch {
		case hasSection(c, "metadata_label_values"):
			label, _ := c.Section("metadata_label_values")
			plan, err = promql.LowerMetadataLabelValues(
				context.Background(), expr, fixtureSchema, start, end, strings.TrimSpace(label),
			)
		case hasSection(c, "metadata_label_names"):
			plan, err = promql.LowerMetadataLabelNames(
				context.Background(), expr, fixtureSchema, start, end,
			)
		case strings.Contains(query, "@ start()") || strings.Contains(query, "@ end()"):
			plan, err = promql.LowerAt(context.Background(), expr, fixtureSchema, start, end)
		default:
			if rs, ok := c.Section("range_step"); ok {
				stepDur, perr := time.ParseDuration(strings.TrimSpace(rs))
				if perr != nil {
					t.Fatalf("fixture %s: parse range_step %q: %v", c.Name, rs, perr)
				}
				// Each row of [nativeStrategies] binds one RangeLowerers
				// field to the marker section that opts a fixture into
				// that field's ClickHouse-native strategy; carrying no
				// marker section leaves the all-fan-out default for every
				// field, so a fixture without any marker stays
				// byte-identical.
				lowerers := wireNativeStrategies(func(name string) bool {
					return hasSection(c, name)
				})
				from, to := rangeWindow(c)
				plan, err = promql.LowerAtRangeOpts(context.Background(), expr, fixtureSchema, from, to, stepDur,
					promql.LowerOpts{Lowerers: lowerers})
			} else if hasAnyNativeStrategyMarker(c) {
				// An instant-mode fixture (no `range_step:`) that still
				// carries a nativeStrategies marker section — e.g. a
				// strategy that is ONLY ever instant-eligible, like
				// ExpHistogramMerge (exp_histogram_merge_summap.go, cerberus
				// issue #2757). LowerAtRangeOpts with a zero step and the
				// SAME wired table [LowerAt] itself calls internally, so
				// this is byte-identical to the plain LowerAt branch below
				// whenever no marker is present (wireNativeStrategies then
				// resolves to the all-fan-out default) — the two branches
				// diverge only when a marker section actually opts in.
				lowerers := wireNativeStrategies(func(name string) bool {
					return hasSection(c, name)
				})
				plan, err = promql.LowerAtRangeOpts(context.Background(), expr, fixtureSchema, instantEval, instantEval, 0,
					promql.LowerOpts{Lowerers: lowerers})
			} else {
				plan, err = promql.LowerAt(context.Background(), expr, fixtureSchema, instantEval, instantEval)
			}
		}
		if err != nil {
			t.Fatalf("Lower(%q): %v", query, err)
		}
		sql, args, err := chsql.Emit(context.Background(), plan)
		if err != nil {
			t.Fatalf("Emit: %v", err)
		}

		// Every real lowered plan must pass the fail-closed
		// scan-time-bound invariant: the optimizer's
		// NormalizeScanTimeBound establishes the instant windowed-array
		// leaf scan bound and RequireScanTimeBound verifies it. A panic
		// here would mean this query shape reaches production unbounded.
		optimized := spec.AssertScanTimeBoundAccepts(t, plan)
		optSQL, optArgs, err := chsql.Emit(context.Background(), optimized)
		if err != nil {
			t.Fatalf("Emit(optimized plan): %v", err)
		}
		spec.Match(t, c, map[string]string{
			"sql":            sql,
			"args":           formatArgs(args),
			"chplan":         spec.PrintChplan(plan),
			"sql_optimized":  optSQL,
			"args_optimized": formatArgs(optArgs),
			"settings":       spec.FormatQuerySettings(optimized),
		})
		roundTripResult := spec.RunRoundTripSQL(t, c, optSQL, optArgs)

		// The same optimized plan, emitted for a metrics schema whose
		// timestamp columns are coarser than nanoseconds, must answer
		// exactly what the DateTime64(9) emission answers over the same
		// whole-second samples, with the columns typed `DateTime` and
		// typed `DateTime64(3)`. The differential runs for every statement
		// that reads a metrics timestamp in a way the column's type can
		// change — through a DateTime64-only function, which makes the two
		// emissions differ, or through a native timeSeries* aggregate,
		// which computes in the column's scale whether or not the
		// emissions differ — and costs three extra seeded databases per
		// fixture, which the whole corpus cannot afford inside this lane's
		// timeout.
		dtSQL, dtArgs, err := chsql.Emit(chsql.WithSchemaStrategies(context.Background(),
			chsql.SchemaStrategies{MetricsTimestamp: schema.MetricsTimestampSeconds}), optimized)
		if err != nil {
			t.Fatalf("Emit(optimized plan, DateTime timestamps): %v", err)
		}
		if dtSQL != optSQL || strings.Contains(optSQL, nativeTimeSeriesFnPrefix) {
			spec.RunMetricsTimestampDifferential(t, c,
				spec.Statement{SQL: optSQL, Args: optArgs},
				spec.Statement{SQL: dtSQL, Args: dtArgs})
		}
		spec.AssertRowTypeMatchesDriver(t, optimized, roundTripResult)
		spec.AssertPlanScanRoles(t, plan)
		spec.AssertPlanScanRoles(t, optimized)

		// A fixture carrying a `parity:` section is additionally answered
		// by the REAL upstream Prometheus engine over the same seeded
		// data, and the two answers are compared. Unlike every other
		// assertion in this function, that one has no GOLDEN_UPDATE
		// branch: the reference answer is computed on each run rather
		// than stored, so there is nothing for regeneration to overwrite.
		// See test/spec/parity.go for why the fixture stores the parity
		// CONTRACT and not the parity ANSWER.
		parityStart, parityEnd, parityStep := instantEval, instantEval, time.Duration(0)
		if strings.Contains(query, "@ start()") || strings.Contains(query, "@ end()") {
			// These fixtures lower with the fixed [start, end] window
			// above, not with instantEval, because that is the only way
			// `start()` and `end()` resolve to distinguishable instants.
			// Handing the reference engine instantEval instead would ask
			// it a different question than the one cerberus was lowered
			// for, and every such fixture would "disagree" for a reason
			// that has nothing to do with its query.
			parityStart, parityEnd = start, end
		}
		if rs, ok := c.Section("range_step"); ok {
			d, perr := time.ParseDuration(strings.TrimSpace(rs))
			if perr != nil {
				t.Fatalf("fixture %s: parse range_step %q: %v", c.Name, rs, perr)
			}
			from, to := rangeWindow(c)
			parityStart, parityEnd, parityStep = from, to, d
		}
		spec.RunParity(t, c, spec.ParityEval{Start: parityStart, End: parityEnd, Step: parityStep}, roundTripResult)
	})
}

// Per-op error-path coverage lives in op-specific *_test.go files now —
// see aggregate_test.go (topk/bottomk/count_values argument shapes) and
// binary_test.go (BinaryExpr vector-vector rejection paths). The
// previously-tested "topk without" rejection no longer exists: as of
// the topk/bottomk without(...) lowering, `topk(K, v) without (l)`
// lowers into chplan.TopK with a MapWithoutKeys partition expression.

// nativeTimeSeriesFnPrefix is the name prefix of ClickHouse's native
// timeSeries* aggregates.
const nativeTimeSeriesFnPrefix = "timeSeries"

// hasSection reports whether the fixture carries the named section at
// all — the marker-section idiom the fixture switches on.
func hasSection(c *spec.Case, name string) bool {
	_, ok := c.Section(name)
	return ok
}

// hasAnyNativeStrategyMarker reports whether c carries ANY of
// [nativeStrategies]' marker sections — the instant-mode (no
// `range_step:`) counterpart of the range-mode branch's own per-row
// lookup, letting an instant-only strategy (ExpHistogramMerge) opt a
// fixture into [promql.LowerAtRangeOpts] instead of the plain
// no-opts [promql.LowerAt].
func hasAnyNativeStrategyMarker(c *spec.Case) bool {
	for _, ns := range nativeStrategies {
		if hasSection(c, ns.section) {
			return true
		}
	}
	return false
}

// nonEmptyLines splits a fixture section into its non-blank lines,
// trimmed. Used by list-shaped sections such as `resource_labels:`.
func nonEmptyLines(body string) []string {
	var out []string
	for ln := range strings.SplitSeq(body, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			out = append(out, ln)
		}
	}
	return out
}

func formatArgs(args []any) string {
	if len(args) == 0 {
		return "(none)\n"
	}
	var b strings.Builder
	for i, a := range args {
		fmt.Fprintf(&b, "[%d] %T = %#v\n", i, a, a)
	}
	return b.String()
}
