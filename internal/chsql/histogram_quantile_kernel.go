package chsql

import (
	"fmt"
	"slices"

	"github.com/tsouza/cerberus/internal/chplan"
)

// hqKernelArrayType is the type of each argument of the native quantile
// kernel. ClickHouse converts no argument of a WebAssembly function, so each
// one is cast to it.
const hqKernelArrayType = "Array(Float64)"

// hqKernelInput is the input a native kernel's SELECT reads: the producer's
// rows, and which of their columns are the bucket arrays.
type hqKernelInput struct {
	rows           Frag
	counts, bounds string
}

// classicKernelInput resolves the native kernel's input off h's.
func (e *emitter) classicKernelInput(owner string, h *chplan.HistogramQuantile) (hqKernelInput, error) {
	if h.PhiExpr != nil || h.Fraction != nil {
		return hqKernelInput{}, fmt.Errorf("%w: %s.NativeKernel with a computed phi or a fraction", ErrUnsupported, owner)
	}
	if h.Input == nil {
		return hqKernelInput{}, fmt.Errorf("%w: %s.Input is nil", ErrUnsupported, owner)
	}
	counts, err := histogramFieldChildColumn(owner, h.Input, chplan.HistogramFieldBucketCounts, false)
	if err != nil {
		return hqKernelInput{}, err
	}
	bounds, err := histogramFieldChildColumn(owner, h.Input, chplan.HistogramFieldExplicitBounds, false)
	if err != nil {
		return hqKernelInput{}, err
	}
	rows, err := e.subqueryFrag(h.Input)
	if err != nil {
		return hqKernelInput{}, err
	}
	return hqKernelInput{rows: rows, counts: counts, bounds: bounds}, nil
}

// quantiles calls the native kernel function on the row's ladder: the array of
// its quantiles at phis, which must not be empty. The kernel does all of
// BucketQuantile, the coalescing and the repair included.
//
// The guard is part of the first phi, an argument of the call, so ClickHouse
// evaluates it over a whole block before the kernel reads any of it.
func (in hqKernelInput) quantiles(function string, phis []float64) Frag {
	args := make([]Frag, len(phis))
	for i, phi := range phis {
		args[i] = InlineLit(phi)
	}
	args[0] = Add(args[0], in.guard())
	return Call(function,
		Cast(Array(args...), hqKernelArrayType),
		Cast(Col(in.counts), hqKernelArrayType),
		Cast(Col(in.bounds), hqKernelArrayType))
}

// guard aborts the statement on a ladder the kernel is not used for, and is 0
// on every other one. The kernel answers as the generated SQL does on a ladder
// with one count more than bounds, or with no counts, up to
// classicRepairExactRungCap rungs. Past that cap the SQL repairs without
// Prometheus's tolerance, where the kernel keeps it; and a ladder of any other
// shape is no Prometheus histogram: the SQL interpolates one with as many
// counts as bounds, where the kernel answers NaN.
func (in hqKernelInput) guard() Frag {
	rungs := func() Frag { return Call("length", Col(in.counts)) }
	return Call("throwIf", Or(
		Gt(rungs(), InlineLit(classicRepairExactRungCap)),
		And(Neq(rungs(), InlineLit(0)), Neq(rungs(), Add(Call("length", Col(in.bounds)), InlineLit(1)))),
	), InlineLit(chplan.NativeKernelInputMessage))
}

// emitHistogramQuantileKernel renders h through its native kernel: one SELECT
// over the input that carries the group keys and calls the kernel. ClickHouse
// resolves a name to a select list's alias before an input column, so an
// output named like a bucket array would hide it from the call; h's generated
// SQL, which reads the arrays a stage below, answers such a node.
func (e *emitter) emitHistogramQuantileKernel(h *chplan.HistogramQuantile, outputs []hqOutput) error {
	in, err := e.classicKernelInput("HistogramQuantile", h)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(outputs, func(o hqOutput) bool { return o.alias == in.counts || o.alias == in.bounds }) {
		generated := *h
		generated.NativeKernel = ""
		return e.emitHistogramQuantileOutputs(&generated, outputs)
	}
	value := Subscript(in.quantiles(h.NativeKernel, []float64{h.Phi}), InlineLit(1))
	return e.emitSelect(hqSelectOutputs(NewQuery().From(in.rows), h, value, outputs))
}

// emitHistogramQuantilesKernel renders q through its histogram's native
// kernel: one call per input row answers every level, and hqLevelRows expands
// the answers.
func (e *emitter) emitHistogramQuantilesKernel(q *chplan.HistogramQuantiles) error {
	h := q.Histogram
	in, err := e.classicKernelInput("HistogramQuantiles", h)
	if err != nil {
		return err
	}
	phis := make([]float64, len(q.Levels))
	for i, level := range q.Levels {
		phis[i] = level.Phi
	}
	valued := NewQuery()
	for _, column := range h.Input.RowType().Columns {
		if column.Name != in.counts && column.Name != in.bounds {
			valued.Select(Col(column.Name))
		}
	}
	valued.Select(As(in.quantiles(h.NativeKernel, phis), hqLevelsColumn)).From(in.rows)
	return e.emitSelect(hqLevelRows(valued, hqLevelGrouping{
		groupBy:          h.GroupBy,
		groupByAliases:   h.GroupByAliases,
		attributesColumn: h.AttributesColumn,
		labelName:        q.LabelName,
	}, q.Levels))
}
