//go:build agpl_oracle

package loki_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	reference "github.com/tsouza/cerberus/test/spec/parityoracle/logql"
)

// TestVectorMatchRefusalTextMatchesUpstream asks Loki's own engine every
// vectorMatchRefusals query and requires the text the handler tests expect.
func TestVectorMatchRefusalTextMatchesUpstream(t *testing.T) {
	t.Parallel()

	var streams []reference.Stream
	for _, lbls := range vectorMatchStreams {
		streams = append(streams, reference.Stream{
			Labels:  lbls,
			Entries: []reference.Entry{{TMillis: vectorMatchBase.Add(time.Minute).UnixMilli(), Line: "a"}},
		})
	}
	instant := vectorMatchBase.Add(3 * time.Minute)
	for _, tc := range vectorMatchRefusals {
		for kind, q := range map[string]reference.Query{
			"range":   {Expr: tc.query, Start: vectorMatchBase, End: vectorMatchBase.Add(10 * time.Minute), Step: time.Minute},
			"instant": {Expr: tc.query, Start: instant, End: instant},
		} {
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
