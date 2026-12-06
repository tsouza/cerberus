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

// ResolveSearchSpanSets gives each of summaries, shaped from a search whose
// result meta is meta, the spansets reference Tempo returns for its trace,
// when the search's own rows are one per trace or per group rather than its
// spans (metaKeySpanSetsPlan). It reads those spans for the summaries' traces
// alone, in batches as a drain does, and keeps every other summary field as
// it is. spss caps the spans of each spanset as toTraceSummaries does. A
// search whose rows are its spans has its spansets already and is left
// unchanged.
func (h *Handler) ResolveSearchSpanSets(ctx context.Context, meta engine.Meta, summaries []TraceSummary, spss int) error {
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
	for i := range summaries {
		found := byTrace[summaries[i].TraceID]
		summaries[i].SpanSets = found.SpanSets
		summaries[i].SpanSet = found.SpanSet
	}
	return nil
}
