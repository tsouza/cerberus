package chplan

// The bounds a statement that calls a native kernel ([HistogramQuantile]'s
// NativeKernel) runs within. The kernel runs inside ClickHouse's WebAssembly
// sandbox, which aborts the whole statement when one call exceeds its fuel or
// its memory, so what one call can receive is bounded on every axis: the rows
// by NativeKernelMaxBlockRows, the levels by NativeKernelMaxLevels, and the
// rungs of a ladder by the emitter's guard ([NativeKernelInputMessage]).
//
// The largest call those bounds allow (1,024 rows of 2,000 rungs at 100
// levels) takes under 400,000 of the 1,000,000 units NativeKernelMaxFuel
// grants, and between 32 and 48 MiB of the 128 MiB a server grants a call by
// default, on ClickHouse 26.6.8 and 26.8.48. test/chserver's native-kernel
// bounds test runs that call.
const (
	// NativeKernelMaxBlockRows is the webassembly_udf_max_input_block_size a
	// kernel's statement runs under: how many rows ClickHouse hands the
	// kernel in one call.
	NativeKernelMaxBlockRows = 1024
	// NativeKernelMaxLevels is how many quantiles one call may ask of a
	// ladder; a histogram_quantiles over more keeps the generated SQL.
	NativeKernelMaxLevels = 100
	// NativeKernelMaxFuel is the webassembly_udf_max_fuel a kernel's
	// statement runs under. ClickHouse's own default, 100,000, is less than
	// the largest call needs.
	NativeKernelMaxFuel = 1_000_000
)

// NativeKernelInputMessage is the `throwIf` message a statement that calls a
// native kernel aborts with when a row's ladder is one the kernel is not used
// for: longer than the ladders the kernel and the generated SQL repair alike,
// or without exactly one count more than it has bounds. The engine answers the
// query with the generated SQL instead ([WithoutNativeKernels]).
const NativeKernelInputMessage = "a histogram ladder is outside the native kernel's domain"

// HasNativeKernel reports whether plan calls a native kernel anywhere, the
// plans embedded in its expressions included.
func HasNativeKernel(plan Node) bool {
	found := false
	forEachHistogramQuantile(plan, func(h *HistogramQuantile) {
		found = found || h.NativeKernel != ""
	})
	return found
}

// WithoutNativeKernels returns a copy of plan that computes with generated SQL
// everything plan asks a native kernel for. plan itself is not changed.
func WithoutNativeKernels(plan Node) Node {
	plan = CloneNode(plan)
	forEachHistogramQuantile(plan, func(h *HistogramQuantile) { h.NativeKernel = "" })
	return plan
}

// forEachHistogramQuantile calls visit on every classic-histogram quantile of
// plan, the ones a HistogramQuantiles wraps included.
func forEachHistogramQuantile(plan Node, visit func(*HistogramQuantile)) {
	if plan == nil {
		return
	}
	WalkDeep(plan, func(n Node) bool {
		switch v := n.(type) {
		case *HistogramQuantile:
			visit(v)
		case *HistogramQuantiles:
			if v.Histogram != nil {
				visit(v.Histogram)
			}
		}
		return true
	})
}
