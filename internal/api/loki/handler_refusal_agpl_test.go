//go:build agpl_oracle

package loki_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	reference "github.com/tsouza/cerberus/test/spec/parityoracle/logql"
)

// TestVectorMatchRefusalTextMatchesUpstream asks Loki's own engine every
// vectorMatchRefusals query and requires the text the handler tests expect.
func TestVectorMatchRefusalTextMatchesUpstream(t *testing.T) {
	t.Parallel()

	streams := referenceVectorMatchStreams()
	for _, tc := range vectorMatchRefusals {
		for kind, q := range referenceVectorMatchQueries(tc.query) {
			t.Run(tc.name+", "+kind, func(t *testing.T) {
				t.Parallel()
				got, err := reference.Evaluate(t, streams, q)
				if !errors.Is(err, reference.ErrReferenceEvaluation) {
					t.Fatalf("Loki's engine did not refuse the query: result %v, err %v", got, err)
				}
				text := strings.TrimPrefix(err.Error(), reference.ErrReferenceEvaluation.Error()+": ")
				if text != tc.want {
					t.Fatalf("Loki's text: got %q, want %q", text, tc.want)
				}
			})
		}
	}
}

// TestVectorMatchAnswerMatchesUpstream asks Loki's own engine every
// vectorMatchAnswers query and requires the number of series the handler
// tests expect.
func TestVectorMatchAnswerMatchesUpstream(t *testing.T) {
	t.Parallel()

	streams := referenceVectorMatchStreams()
	for _, tc := range vectorMatchAnswers {
		for kind, q := range referenceVectorMatchQueries(tc.query) {
			t.Run(tc.name+", "+kind, func(t *testing.T) {
				t.Parallel()
				got, err := reference.Evaluate(t, streams, q)
				if err != nil {
					t.Fatalf("Loki's engine refused the query: %v", err)
				}
				series := map[string]bool{}
				for _, sample := range got {
					series[fmt.Sprint(sample.Labels)] = true
				}
				if len(series) != tc.series {
					t.Fatalf("Loki answers %d series, want %d: %v", len(series), tc.series, got)
				}
			})
		}
	}
}

// referenceVectorMatchStreams are vectorMatchStreams as the reference engine
// reads them.
func referenceVectorMatchStreams() []reference.Stream {
	var streams []reference.Stream
	for _, lbls := range vectorMatchStreams {
		streams = append(streams, reference.Stream{
			Labels:  lbls,
			Entries: []reference.Entry{{TMillis: vectorMatchBase.Add(time.Minute).UnixMilli(), Line: "a"}},
		})
	}
	return streams
}

// referenceVectorMatchQueries are the two requests askVectorMatch makes of
// expr.
func referenceVectorMatchQueries(expr string) map[string]reference.Query {
	instant := vectorMatchBase.Add(3 * time.Minute)
	return map[string]reference.Query{
		"range":   {Expr: expr, Start: vectorMatchBase, End: vectorMatchBase.Add(10 * time.Minute), Step: time.Minute},
		"instant": {Expr: expr, Start: instant, End: instant},
	}
}
