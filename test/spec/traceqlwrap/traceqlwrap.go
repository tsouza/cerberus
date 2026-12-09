// Package spec — TraceQL wrap-projection reconstruction (build-tag-free).
//
// Layer 2a's TraceQL fixtures (internal/traceql/lower_test.go) capture the
// `-- sql --` section BEFORE engine.QueryPlan's wrap-projection stage
// (ProjectSamples), which traceqlLang.ProjectSamples always applies via
// wrapWithSampleProjection before optimizing/emitting (see
// internal/api/tempo/handler.go). For a search-shaped query (everything
// except a metrics-pipeline expression), the recorded SQL is therefore SQL
// that never reaches a real ClickHouse server in production — issue #1635
// fixed this gap for the `strict-scan` differential
// (strictscan_integration_test.go); issue #1653 closes the identical gap in
// the chDB round-trip lane (RunRoundTrip, runner_chdb.go), which backs the
// required `roundtrip (traceql)` status check.
//
// ReconstructSearchWrap is the ONE reconstruction path both lanes
// share, so a change to the wrap logic (or to how a fixture's
// search_limit/search_window sections thread through) only needs updating
// here. It is build-tag-free (unlike its two callers — chdb and integration
// respectively) because it has no execution-substrate dependency of its own:
// it only parses + lowers + re-emits, using the exact same tempo.Lang the
// production /api/search handler drives.
package traceqlwrap

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	traceqllower "github.com/tsouza/cerberus/internal/traceql"
	traceqlast "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/test/spec"
)

// explainStep is passed to tempo.NewExplainLang but never
// actually exercised: ReconstructSearchWrap only calls lang.Parse for
// fixtures whose query is NOT a metrics pipeline, so explainLang.Parse
// always takes its non-metrics branch, which ignores step. Kept a nonzero,
// human-legible value only to satisfy NewExplainLang's documented "must be
// > 0" contract defensively.
const explainStep = time.Minute

// ReconstructSearchWrap reconstructs the wrap-projected SQL
// production actually sends to ClickHouse for a TraceQL round-trip
// fixture's search-shaped plan. c must carry a `query.traceql` section (the
// TraceQL round-trip fixture contract); optional `search_limit` /
// `search_window` sections thread the same bounded-scan shape
// internal/traceql/lower_test.go feeds the fixture's own `-- chplan --` /
// `-- sql --` sections.
//
// ok is false — sqlStr/args are the zero value, err is nil — in two cases a
// caller must treat as "leave the fixture's original SQL/args untouched":
//   - c has no `query.traceql` section (it isn't a TraceQL fixture at all).
//   - the query IS TraceQL but lowers through a metrics pipeline (`| rate()`,
//     `| count_over_time() by (...)`, …). Metrics-pipeline queries never
//     reach traceqlLang in production — /api/metrics/query_range routes them
//     through the entirely separate metricsLang
//     (internal/api/tempo/metrics_query_range.go), whose own hand-rolled
//     wrap this reconstruction does not represent.
//
// Reconstruction mirrors /api/search's own Lang exactly: tempo.NewExplainLang
// embeds the SAME unexported traceqlLang the handler drives, so Parse +
// ProjectSamples here are byte-for-byte what engine.QueryPlan would run for
// this query.
func ReconstructSearchWrap(c *spec.Case) (sqlStr string, args []any, ok bool, err error) {
	plan, ok, err := ReconstructSearchWrapPlan(c)
	if err != nil || !ok {
		return "", nil, ok, err
	}
	sqlStr, args, err = chsql.Emit(context.Background(), plan)
	if err != nil {
		return "", nil, false, fmt.Errorf("chsql.Emit(wrapped): %w", err)
	}
	return sqlStr, args, true, nil
}

// ReconstructSearchWrapPlan is [ReconstructSearchWrap]'s
// plan-level twin: it returns the WRAPPED, pre-optimizer chplan.Node
// instead of already-emitted SQL, so a caller can run its own optimizer
// pass before emitting — see internal/traceql/lower_test.go's post-
// optimizer round-trip check (issue #1700), which needs the wrapped shape
// production actually optimizes for search-shaped queries, not the raw
// pre-wrap plan its own `-- chplan --` / `-- sql --` golden sections
// capture. ok/err follow the exact same contract as
// ReconstructSearchWrap; see that function's doc comment for the
// two "leave the fixture's original plan untouched" cases.
//
// A windowed search /api/search answers in two statements — its traces
// chosen over the request window, then read drained over the widened window
// (tempo.SearchResult) — is reconstructed as the one statement that reads the
// same rows (tempo.ChosenTracesSource), so a fixture's expected rows are the
// search's answer.
func ReconstructSearchWrapPlan(c *spec.Case) (plan chplan.Node, ok bool, err error) {
	query, hasQuery := c.Section("query.traceql")
	if !hasQuery {
		return nil, false, nil
	}
	query = strings.TrimSpace(query)

	expr, err := traceqlast.Parse(query)
	if err != nil {
		return nil, false, fmt.Errorf("traceql parse: %w", err)
	}
	if expr.MetricsPipeline != nil || expr.MetricsSecondStage != nil {
		return nil, false, nil
	}

	ctx := context.Background()
	limit, hasLimit, err := c.SearchLimit()
	if err != nil {
		return nil, false, err
	} else if hasLimit {
		ctx = traceqllower.WithSearchTraceLimit(ctx, limit)
	}
	if start, end, hasWindow, err := c.SearchWindow(); err != nil {
		return nil, false, err
	} else if hasWindow {
		ctx = traceqllower.WithSearchWindow(ctx, start, end)
	}

	s := schema.DefaultOTelTraces()
	lang := tempo.NewExplainLang(s, explainStep)
	rawPlan, meta, err := lang.Parse(ctx, query)
	if err != nil {
		return nil, false, fmt.Errorf("traceql lower (wrap reconstruction): %w", err)
	}
	// A windowed search whose chosen traces /api/search reads drained, in a
	// statement of its own, is answered here by one statement over the same
	// rows (tempo.ChosenTracesSource), so its expected rows are the search's.
	if hasLimit {
		drained, _, err := lang.Parse(traceqllower.WithSearchDrain(ctx), query)
		if err != nil {
			return nil, false, fmt.Errorf("traceql lower (drain reconstruction): %w", err)
		}
		rawPlan, _ = tempo.ChosenTracesSource(ctx, rawPlan, drained, s, limit)
	}
	wrapped, err := lang.ProjectSamples(rawPlan, meta)
	return wrapped, true, err
}
