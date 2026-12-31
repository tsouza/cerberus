//go:build agpl_oracle

package logql

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/prometheus/prometheus/model/labels"
)

// logQuerier answers a log query's entries as Loki's chunks do: the stream's
// labels select it, and the query's own pipeline processes each line with the
// entry's structured metadata beside those labels. It answers samples as the
// upstream in-process querier it embeds does, without the metadata.
type logQuerier struct {
	logql.MockQuerier
	streams []Stream
}

func newLogQuerier(streams []Stream) logQuerier {
	return logQuerier{logql.NewMockQuerier(mockQuerierShards, toLokiStreams(streams)), streams}
}

// SelectLogs implements [logql.Querier].
func (q logQuerier) SelectLogs(_ context.Context, req logql.SelectLogParams) (iter.EntryIterator, error) {
	if len(req.Shards) > 0 {
		return nil, fmt.Errorf("sharded log query %q: the reference reads whole streams", req.Selector)
	}
	expr, err := req.LogSelector()
	if err != nil {
		return nil, err
	}
	pipeline, err := expr.Pipeline()
	if err != nil {
		return nil, err
	}
	answered := map[string]*logproto.Stream{}
	for _, s := range q.streams {
		stream := labels.FromMap(s.Labels)
		if slices.ContainsFunc(expr.Matchers(), func(m *labels.Matcher) bool { return !m.Matches(stream.Get(m.Name)) }) {
			continue
		}
		lines := pipeline.ForStream(stream)
		for _, e := range s.Entries {
			line, lbls, keep := lines.Process(e.TNanos, []byte(e.Line), labels.FromMap(e.Metadata))
			if !keep {
				continue
			}
			out, ok := answered[lbls.String()]
			if !ok {
				out = &logproto.Stream{Labels: lbls.String()}
				answered[out.Labels] = out
			}
			out.Entries = append(out.Entries, logproto.Entry{Timestamp: time.Unix(0, e.TNanos).UTC(), Line: string(line)})
		}
	}
	entries := make([]iter.EntryIterator, 0, len(answered))
	for _, s := range answered {
		slices.SortStableFunc(s.Entries, func(a, b logproto.Entry) int { return a.Timestamp.Compare(b.Timestamp) })
		entries = append(entries, iter.NewTimeRangedIterator(iter.NewStreamIterator(*s), req.Start, req.End))
	}
	return iter.NewSortEntryIterator(entries, req.Direction), nil
}
