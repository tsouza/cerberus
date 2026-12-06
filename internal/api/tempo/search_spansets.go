package tempo

import (
	"context"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/engine"
)

// metaKeySpanSetsPlan keys, in engine.Meta.Extra, the span rows of the
// spansets a search whose last stage collapses its spans returns (a spanset
// aggregate, by() or coalesce(): traceql.LowerSearch). Absent, or a nil
// node, for every other search, whose own rows are those spans.
const metaKeySpanSetsPlan = "spanSetsPlan"

// SearchSummaries shapes run, a search SearchResult ran for limit, into the
// trace summaries /api/search and the gRPC Search stream answer, with their
// metrics and the span rows the search drained (SearchMetricsFor). It is the
// one sequence both transports follow:
//
//  1. group the rows into summaries, each spanset capped at spss spans;
//  2. account them BEFORE the truncation (SearchMetricsFor documents why the
//     pre-truncation grouping is the canonical InspectedTraces);
//  3. truncate them to limit;
//  4. read the spansets of a search whose rows collapse its spans
//     (resolveSearchSpanSets), whose failure fails the search;
//  5. resolve the root of each trace whose rows lack it (ResolveSearchRoots)
//     — typical for a structural join, which projects only matched
//     children, and for a filter that never matches the root — where a
//     failure WARN-degrades instead of failing the search: the affected
//     summaries keep the earliest matched span's name and service, since the
//     failure leaves unknown whether the trace has a root, and reference
//     Tempo likewise treats root metadata as best-effort;
//  6. finish them (FinishTraceSummaries).
func (h *Handler) SearchSummaries(ctx context.Context, run SearchRun, limit, spss int) ([]TraceSummary, SearchMetrics, int, error) {
	res := run.Result
	summaries, missingRoots := toTraceSummaries(res.Samples, spss)
	metrics, inspectedSpans := SearchMetricsFor(summaries, res.Samples)
	summaries, missingRoots = TruncateSummaries(summaries, missingRoots, limit)
	if err := h.resolveSearchSpanSets(ctx, res.Meta, summaries, spss); err != nil {
		return nil, SearchMetrics{}, 0, err
	}
	if len(missingRoots) > 0 {
		if err := h.ResolveSearchRoots(ctx, run, summaries, missingRoots); err != nil {
			h.Logger.Warn("cerberus tempo root-span lookup failed", "err", err, "missing", len(missingRoots))
		}
	}
	FinishTraceSummaries(summaries, res.Meta)
	return summaries, metrics, inspectedSpans, nil
}

// resolveSearchSpanSets gives each of summaries, shaped from a search whose
// result meta is meta, the spansets reference Tempo returns for its trace,
// when the search's own rows are one per trace or per group rather than its
// spans (metaKeySpanSetsPlan). It reads those spans for the summaries' traces
// alone, in batches as a drain does, and keeps every other summary field as
// it is. spss caps the spans of each spanset as toTraceSummaries does. A
// search whose rows are its spans has its spansets already and is left
// unchanged.
func (h *Handler) resolveSearchSpanSets(ctx context.Context, meta engine.Meta, summaries []TraceSummary, spss int) error {
	plan, _ := meta.Extra[metaKeySpanSetsPlan].(chplan.Node)
	if plan == nil || len(summaries) == 0 {
		return nil
	}
	ids := make([]string, len(summaries))
	for i, summary := range summaries {
		ids[i] = summary.TraceID
	}
	res, err := h.runChosen(ctx, plan, ids, meta)
	if err != nil {
		return err
	}
	withSpans, _ := toTraceSummaries(res.Samples, spss)
	byTrace := make(map[string]TraceSummary, len(withSpans))
	for _, summary := range withSpans {
		byTrace[summary.TraceID] = summary
	}
	missing := 0
	for i := range summaries {
		found, ok := byTrace[summaries[i].TraceID]
		if !ok {
			missing++
			continue
		}
		summaries[i].SpanSets = found.SpanSets
		summaries[i].SpanSet = found.SpanSet
	}
	if missing > 0 {
		// Both statements read the same rows, so only spans ingested
		// between the two leave a trace without spansets.
		h.Logger.Warn("cerberus tempo search spanset rows lack traces the search answered", "missing", missing)
	}
	return nil
}
