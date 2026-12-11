package promql_test

import (
	"context"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestLower_VectorMatch_Cardinality covers the group_left /
// group_right cardinality + extra-label edges:
//
//   - group_left(<labels>) populates chplan.VectorJoin.Card +
//     Include and routes the named labels from the right side onto
//     the output via mapConcat at SQL emission time.
//   - group_right is the mirror.
//   - One-to-one matching on a subset of labels (`on(...)` or
//     `ignoring(...)`) embeds the runtime "many-to-many matching
//     not allowed" guard, so the cardinality violation surfaces as a
//     CH error rather than a silent cross-product.
//   - Default (full-Attributes) matching skips the runtime guard —
//     uniqueness is guaranteed by construction.
//
// manyToManyGuardSQL is the emitted duplicate-series guard, verbatim. Three
// details of its shape are load-bearing and all are asserted by matching the
// whole clause rather than a loose `throwIf` substring:
//
//   - It rides in the join's WHERE, not in a SELECT list. ClickHouse's
//     analyzer prunes a SELECT-list expression nothing reads, throwIf's side
//     effect included, so a guard planted there never fires (#1734); a WHERE
//     conjunct decides which rows survive, so nothing can prune it. `throwIf`
//     returns 0 on success, hence `= 0`.
//   - It reads both sides' series counts, so ClickHouse cannot push it below
//     the JOIN onto one side, where it would fire whether or not the other
//     operand has a row to pair a duplicate with.
//   - The message is inlined rather than bound as `?`, because ClickHouse
//     requires throwIf's message to be a compile-time constant.
var manyToManyGuardSQL = "WHERE throwIf(greatest(L.`_join_n`, R.`_join_n`) > 1, '" +
	chplan.ManyToManyMatchMessage + "') = 0"

// seriesCountSQL is the per-side aggregate a "one" side counts its match
// group's distinct series with.
const seriesCountSQL = "uniqExact(mapSort(`Attributes`)) AS `_join_n`"

func TestLower_VectorMatch_Cardinality(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := parser.NewParser(parser.Options{})

	t.Run("group_left populates Card + Include", func(t *testing.T) {
		t.Parallel()
		expr, err := p.ParseExpr(`up * on(job) group_left(env) info_metric`)
		if err != nil {
			t.Fatalf("ParseExpr: %v", err)
		}
		plan, err := promql.Lower(context.Background(), expr, s)
		if err != nil {
			t.Fatalf("Lower: %v", err)
		}
		vj, ok := plan.(*chplan.VectorJoin)
		if !ok {
			t.Fatalf("expected *chplan.VectorJoin, got %T", plan)
		}
		if vj.Card != chplan.CardManyToOne {
			t.Errorf("Card = %v, want CardManyToOne", vj.Card)
		}
		if got, want := vj.Include, []string{"env"}; !equalStrings(got, want) {
			t.Errorf("Include = %v, want %v", got, want)
		}
	})

	t.Run("group_right populates Card + Include (mirror)", func(t *testing.T) {
		t.Parallel()
		expr, err := p.ParseExpr(`info_metric * on(job) group_right(env) up`)
		if err != nil {
			t.Fatalf("ParseExpr: %v", err)
		}
		plan, err := promql.Lower(context.Background(), expr, s)
		if err != nil {
			t.Fatalf("Lower: %v", err)
		}
		vj, ok := plan.(*chplan.VectorJoin)
		if !ok {
			t.Fatalf("expected *chplan.VectorJoin, got %T", plan)
		}
		if vj.Card != chplan.CardOneToMany {
			t.Errorf("Card = %v, want CardOneToMany", vj.Card)
		}
		if got, want := vj.Include, []string{"env"}; !equalStrings(got, want) {
			t.Errorf("Include = %v, want %v", got, want)
		}
	})

	t.Run("group_left with multiple include labels", func(t *testing.T) {
		t.Parallel()
		expr, err := p.ParseExpr(`up * on(job) group_left(env, region) info_metric`)
		if err != nil {
			t.Fatalf("ParseExpr: %v", err)
		}
		plan, err := promql.Lower(context.Background(), expr, s)
		if err != nil {
			t.Fatalf("Lower: %v", err)
		}
		vj := plan.(*chplan.VectorJoin)
		if got, want := vj.Include, []string{"env", "region"}; !equalStrings(got, want) {
			t.Errorf("Include = %v, want %v", got, want)
		}

		sql, args, err := chsql.Emit(context.Background(), plan)
		if err != nil {
			t.Fatalf("Emit: %v", err)
		}
		// Include labels are taken from the right side: stripped from
		// the left side's Attributes, then the right side's non-empty
		// values appended.
		if !strings.Contains(sql, "mapConcat(mapFilter((k, v) -> NOT (k IN (?, ?)), L.`Attributes`), "+
			"mapFilter((k, v) -> (k IN (?, ?)) AND (v != ?), R.`Attributes`))") {
			t.Errorf("expected mapConcat overlay in SQL; got:\n%s", sql)
		}
		// Bound args carry both include labels.
		argStrs := stringArgs(args)
		if !containsAll(argStrs, []string{"env", "region"}) {
			t.Errorf("expected args to include env + region; got %v", argStrs)
		}
	})

	t.Run("on(...) one-to-one embeds runtime cardinality guard", func(t *testing.T) {
		t.Parallel()
		expr, err := p.ParseExpr(`up * on(job) up`)
		if err != nil {
			t.Fatalf("ParseExpr: %v", err)
		}
		plan, err := promql.Lower(context.Background(), expr, s)
		if err != nil {
			t.Fatalf("Lower: %v", err)
		}
		sql, args, err := chsql.Emit(context.Background(), plan)
		if err != nil {
			t.Fatalf("Emit: %v", err)
		}
		if !strings.Contains(sql, manyToManyGuardSQL) {
			t.Errorf("expected %q in SQL; got:\n%s", manyToManyGuardSQL, sql)
		}
		// The message must NOT be bound: ClickHouse rejects a throwIf whose
		// message is a query parameter rather than a compile-time constant.
		argStrs := stringArgs(args)
		if containsAll(argStrs, []string{chplan.ManyToManyMatchMessage}) {
			t.Errorf("guard message must be inlined, not bound; args = %v", argStrs)
		}
	})

	t.Run("ignoring(...) one-to-one embeds runtime cardinality guard", func(t *testing.T) {
		t.Parallel()
		expr, err := p.ParseExpr(`up - ignoring(instance) up`)
		if err != nil {
			t.Fatalf("ParseExpr: %v", err)
		}
		plan, err := promql.Lower(context.Background(), expr, s)
		if err != nil {
			t.Fatalf("Lower: %v", err)
		}
		sql, _, err := chsql.Emit(context.Background(), plan)
		if err != nil {
			t.Fatalf("Emit: %v", err)
		}
		if !strings.Contains(sql, manyToManyGuardSQL) {
			t.Errorf("expected %q in SQL; got:\n%s", manyToManyGuardSQL, sql)
		}
	})

	t.Run("default full-Attributes match skips runtime guard", func(t *testing.T) {
		t.Parallel()
		expr, err := p.ParseExpr(`up + up`)
		if err != nil {
			t.Fatalf("ParseExpr: %v", err)
		}
		plan, err := promql.Lower(context.Background(), expr, s)
		if err != nil {
			t.Fatalf("Lower: %v", err)
		}
		sql, _, err := chsql.Emit(context.Background(), plan)
		if err != nil {
			t.Fatalf("Emit: %v", err)
		}
		// Per-series argMax by full Attributes guarantees uniqueness;
		// no throwIf guard needed.
		if strings.Contains(sql, "throwIf") {
			t.Errorf("did not expect throwIf for full-Attributes match; got:\n%s", sql)
		}
	})

	t.Run("group_left on the many side keeps per-series granularity", func(t *testing.T) {
		t.Parallel()
		expr, err := p.ParseExpr(`up * on(job) group_left(env) info_metric`)
		if err != nil {
			t.Fatalf("ParseExpr: %v", err)
		}
		plan, err := promql.Lower(context.Background(), expr, s)
		if err != nil {
			t.Fatalf("Lower: %v", err)
		}
		sql, _, err := chsql.Emit(context.Background(), plan)
		if err != nil {
			t.Fatalf("Emit: %v", err)
		}
		// The "many" (left) side aggregates by Attributes only. It no
		// longer groups by MetricName: the per-side projection emits a
		// constant `'' AS _join_MetricName` (joinMetricNameFrag) instead
		// of reading the operand's MetricName, so MetricName is not a
		// grouping key (a constant cannot be grouped). Per-side
		// aggregation is wrapped in an outer Project that renames
		// `_join_*` aliases back to canonical names, so the GROUP BY
		// clause closes with `)) AS L`.
		if !strings.Contains(sql, "GROUP BY mapSort(`Attributes`))) AS L") {
			t.Errorf("expected left side per-series aggregation; got:\n%s", sql)
		}
		// The join carries the duplicate-series guard.
		if !strings.Contains(sql, manyToManyGuardSQL) {
			t.Errorf("expected the duplicate-series guard %q; got:\n%s", manyToManyGuardSQL, sql)
		}
		// Only the "one" (right) side counts its series: `group_left`
		// declares the left side may legitimately be many, so counting
		// it would reject the very shape the modifier exists to express.
		if n := strings.Count(sql, seriesCountSQL); n != 1 {
			t.Errorf("series count appears %d times, want exactly 1 (the \"one\" side); got:\n%s", n, sql)
		}
	})

	t.Run("group_right swaps the per-side aggregation roles", func(t *testing.T) {
		t.Parallel()
		expr, err := p.ParseExpr(`info_metric * on(job) group_right(env) up`)
		if err != nil {
			t.Fatalf("ParseExpr: %v", err)
		}
		plan, err := promql.Lower(context.Background(), expr, s)
		if err != nil {
			t.Fatalf("Lower: %v", err)
		}
		sql, _, err := chsql.Emit(context.Background(), plan)
		if err != nil {
			t.Fatalf("Emit: %v", err)
		}
		// Right side is the "many" → per-series aggregation. It groups
		// by Attributes only (not MetricName): the per-side projection
		// emits a constant `'' AS _join_MetricName` (joinMetricNameFrag)
		// instead of reading the operand's MetricName. The per-side outer
		// Project closes the inner agg's GROUP BY with a second `)`.
		if !strings.Contains(sql, "GROUP BY mapSort(`Attributes`))) AS R") {
			t.Errorf("expected right side per-series aggregation; got:\n%s", sql)
		}
		// Output MetricName is empty (arithmetic V-V drops `__name__`
		// per PromQL semantics, #355). TimeUnix still comes from R
		// (the many side).
		if !strings.Contains(sql, "SELECT ? AS `MetricName`,") {
			t.Errorf("expected output MetricName to be the empty string (arithmetic V-V drops __name__); got:\n%s", sql)
		}
		if !strings.Contains(sql, "R.`TimeUnix`") {
			t.Errorf("expected output to project R.TimeUnix; got:\n%s", sql)
		}
	})
}

// TestLower_VectorMatch_ManyToMany asserts that a CardManyToMany
// VectorMatching (the parser-internal flag for set ops, but also
// reachable when the upstream parser ever surfaces it for arithmetic)
// errors with Prometheus's canonical "many-to-many matching not
// allowed" wording. The arithmetic-op path never produces
// CardManyToMany today; we drive the error path by hand-building a
// BinaryExpr with the flag set.
func TestLower_VectorMatch_ManyToMany(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := parser.NewParser(parser.Options{})

	// Parse a vector/vector expression and tweak its VectorMatching.
	expr, err := p.ParseExpr(`up + up`)
	if err != nil {
		t.Fatalf("ParseExpr: %v", err)
	}
	bin, ok := expr.(*parser.BinaryExpr)
	if !ok {
		t.Fatalf("expected *parser.BinaryExpr, got %T", expr)
	}
	bin.VectorMatching = &parser.VectorMatching{Card: parser.CardManyToMany}

	if _, err := promql.Lower(context.Background(), expr, s); err == nil {
		t.Fatal("expected many-to-many error, got nil")
	} else if !strings.Contains(err.Error(), "many-to-many matching not allowed") {
		t.Errorf("error %q does not contain 'many-to-many matching not allowed'", err.Error())
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func stringArgs(args []any) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if s, ok := a.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func containsAll(haystack, needles []string) bool {
	set := make(map[string]bool, len(haystack))
	for _, h := range haystack {
		set[h] = true
	}
	for _, n := range needles {
		if !set[n] {
			return false
		}
	}
	return true
}
