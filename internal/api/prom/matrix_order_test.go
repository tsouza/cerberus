package prom

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chclient"
)

// TestMatrixPivots_OrderSeriesByLabelSet pins the series order of both
// matrix pivots — matrixFromCursor (query_range) and matrixFromSamples (a
// matrix-typed /api/v1/query) — to the order the Prometheus engine sorts a
// matrix in: labels.Compare over the answered label sets, name by name and
// then value by value, a label set that is a prefix of another first.
//
// The prometheus/compliance differential tester compares matrices
// ORDER-SENSITIVELY, so the order is part of the answer. The fixture mixes
// series of two and three labels, a label-less series, and the label names
// `a` and `a0`: labels.Compare ranks `a` first, while a byte comparison of
// joined `name=value` strings ranks `a0=` before `a=`, so the expected
// order below is written out by hand rather than derived from any key the
// pivots compute. Both pivots are fed the rows in two different orders.
func TestMatrixPivots_OrderSeriesByLabelSet(t *testing.T) {
	t.Parallel()
	ts := time.Unix(1778457600, 0).UTC()
	samples := []chclient.Sample{
		{MetricName: "x", Labels: map[string]string{"a0": "1"}, Timestamp: ts, Value: 1},
		{MetricName: "demo_num_cpus", Labels: map[string]string{"instance": "h2", "job": "demo"}, Timestamp: ts, Value: 4},
		{MetricName: "x", Labels: map[string]string{"a": "1", "b": "2"}, Timestamp: ts, Value: 1},
		{MetricName: "demo_disk_total_bytes", Labels: map[string]string{"device": "sda1", "instance": "h1", "job": "demo"}, Timestamp: ts, Value: 100},
		{MetricName: "up", Labels: map[string]string{"instance": "h1", "job": "demo"}, Timestamp: ts, Value: 1},
		{MetricName: "x", Labels: map[string]string{}, Timestamp: ts, Value: 1},
		{MetricName: "demo_num_cpus", Labels: map[string]string{"instance": "h1", "job": "demo"}, Timestamp: ts, Value: 4},
		{MetricName: "demo_disk_total_bytes", Labels: map[string]string{"device": "sda1", "instance": "h0", "job": "demo"}, Timestamp: ts, Value: 100},
		{MetricName: "x", Labels: map[string]string{"a": "1"}, Timestamp: ts, Value: 1},
		{MetricName: "up", Labels: map[string]string{"instance": "h0", "job": "demo"}, Timestamp: ts, Value: 1},
	}
	want := []string{
		`{__name__="demo_disk_total_bytes", device="sda1", instance="h0", job="demo"}`,
		`{__name__="demo_disk_total_bytes", device="sda1", instance="h1", job="demo"}`,
		`{__name__="demo_num_cpus", instance="h1", job="demo"}`,
		`{__name__="demo_num_cpus", instance="h2", job="demo"}`,
		`{__name__="up", instance="h0", job="demo"}`,
		`{__name__="up", instance="h1", job="demo"}`,
		`{__name__="x"}`,
		`{__name__="x", a="1"}`,
		`{__name__="x", a="1", b="2"}`,
		`{__name__="x", a0="1"}`,
	}

	pivots := map[string]func(in []chclient.Sample) []MatrixSample{
		"matrixFromCursor": func(in []chclient.Sample) []MatrixSample {
			out, err := matrixFromCursor(&orderTestCursor{samples: in, idx: -1}, ts.Add(-time.Hour), ts.Add(time.Hour), 10*time.Second)
			if err != nil {
				t.Fatalf("matrixFromCursor: %v", err)
			}
			return out
		},
		"matrixFromSamples": matrixFromSamples,
	}
	for name, pivot := range pivots {
		for _, in := range [][]chclient.Sample{samples, reverseSamples(samples)} {
			out := pivot(in)
			got := make([]string, len(out))
			for i, ms := range out {
				got[i] = labels.FromMap(ms.Metric).String()
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s ordered the series\n%s\nPrometheus orders them\n%s", name, strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		}
	}
}

func reverseSamples(in []chclient.Sample) []chclient.Sample {
	out := make([]chclient.Sample, len(in))
	for i, s := range in {
		out[len(in)-1-i] = s
	}
	return out
}

// orderTestCursor is a minimal in-package chclient.Cursor over a fixed
// sample slice (handler_test.go's sliceCursor lives in the external
// prom_test package, out of reach of this internal-package test that
// must call the unexported matrixFromCursor).
type orderTestCursor struct {
	samples []chclient.Sample
	idx     int
}

func (c *orderTestCursor) Next() bool {
	c.idx++
	return c.idx < len(c.samples)
}
func (c *orderTestCursor) Sample() chclient.Sample { return c.samples[c.idx] }
func (c *orderTestCursor) Err() error              { return nil }
func (c *orderTestCursor) Close() error            { return nil }
func (c *orderTestCursor) Inspected() int64 {
	if c.idx > len(c.samples) {
		return int64(len(c.samples))
	}
	return int64(c.idx)
}
