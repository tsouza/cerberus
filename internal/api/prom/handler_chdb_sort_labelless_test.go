//go:build chdb

package prom_test

import (
	"fmt"
	"testing"
	"time"
)

// TestSortOfLabellessSeriesMatchesReference_ChDB answers the sort functions
// over a series with no labels, instant and range, and holds each answer
// to the reference: one series `{}` with its value at every step. The sort
// keeps the first entry of each run of equal keys by comparing each key
// with the one before it, which over no labels is no keys at all.
func TestSortOfLabellessSeriesMatchesReference_ChDB(t *testing.T) {
	srv := newTrimServer(t)
	for _, query := range []string{
		`sort(vector(1))`,
		`sort_desc(vector(1))`,
		`sort(vector(1) * 2)`,
		`sort_by_label(vector(1), "a")`,
		`sort_by_label_desc(vector(1) * 2, "a")`,
	} {
		for _, step := range []time.Duration{0, trimRangeStep} {
			t.Run(fmt.Sprintf("%s/step=%s", query, step), func(t *testing.T) {
				assertTrimParity(t, srv, query, step)
			})
		}
	}
}
