package chsql

import (
	"fmt"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
)

// linear_regression.go renders Prometheus's linearRegression
// (promql/functions.go), the least-squares fit deriv and predict_linear
// answer from, over the window_pairs array of a windowed-array emit. Every
// floating-point operation is the reference's own, in its order, so the
// slope and intercept are its values bit for bit:
//
//   - x is float64(sample.T - interceptTime) / 1e3: the whole milliseconds
//     between the intercept time and the sample, in seconds;
//   - n, Σx, Σy, Σxy and Σx² accumulate sample by sample in time order, each
//     sum carrying its kahansum.Inc compensation, and each compensation is
//     added to its sum once the window is consumed;
//   - covXY = Σxy - Σx·Σy/n, varX = Σx² - Σx·Σx/n, slope = covXY/varX,
//     intercept = Σy/n - slope·Σx/n;
//   - a window whose every value equals its first answers slope 0 and that
//     value as intercept, or NaN for both when the value is infinite.

//
// Each compensated sum is computed array-wise rather than as a sequential
// fold. kahansum.Inc's running sum t = sum + inc never reads the
// compensation, so the running sums are the prefix sums of the increments
// in time order (arrayCumSum adds left to right, one rounding per step), and
// the compensation is itself a running sum of the per-step rounding errors
// ([compensatedSumFrag]).

// Lambda parameter names the regression binds.
const (
	regressionPairParam  = "p"
	regressionXsParam    = "_lr_xs"
	regressionYsParam    = "_lr_ys"
	regressionFirstParam = "_lr_y0"
	regressionIncsParam  = "_lr_inc"
	regressionSumsParam  = "_lr_sum"
	regressionPrevParam  = "_lr_prev"
	regressionStepParam  = "_lr_step"
	regressionTotalParam = "_lr_t"
	regressionXParam     = "x"
	regressionYParam     = "y"
)

// millisPerSecondFloat divides whole milliseconds into Prometheus's
// regression x, in seconds.
const millisPerSecondFloat = float64(millisPerSecond)

// lastElement indexes an array's last element.
const lastElement = -1

// compensatedSumFrag renders the value Prometheus's linearRegression reads
// for one of its sums once the window is consumed: sum + c, where sum and c
// are what kahansum.Inc leaves after adding every element of the Float64
// array incs in order, from (0, 0). sum is the last prefix sum of incs; c is
// the last prefix sum of the rounding errors of those additions
// ([kahanErrorTerms]), or 0 when the last prefix sum is infinite, since
// kahansum.Inc resets c to 0 at an infinite sum and a sum that turns infinite
// stays infinite or turns NaN.
func compensatedSumFrag(incs Frag) Frag {
	inc, sums := BareIdent(regressionIncsParam), func() Frag { return BareIdent(regressionSumsParam) }
	last := func(arr Frag) Frag { return Subscript(arr, InlineLit(int64(lastElement))) }
	prev, step, total := BareIdent(regressionPrevParam), BareIdent(regressionStepParam), BareIdent(regressionTotalParam)
	sumLarger, incLarger := kahanErrorTerms(step, prev, total)
	errors := Call("arrayMap",
		func(b *Builder) {
			b.Lambda([]string{regressionPrevParam, regressionStepParam, regressionTotalParam},
				If(Gte(Call("abs", prev), Call("abs", step)), sumLarger, incLarger))
		},
		Call("arrayPushFront", Call("arrayPopBack", sums()), zeroFloat64()),
		inc,
		sums())
	compensation := If(Call("isInfinite", last(sums())), zeroFloat64(), last(Call("arrayCumSum", errors)))
	return bindFrag(regressionIncsParam, incs,
		bindFrag(regressionSumsParam, Call("arrayCumSum", inc),
			Add(last(sums()), compensation)))
}

// linearRegressionFrag renders the (slope, intercept) tuple Prometheus's
// linearRegression answers for the window_pairs array pairs, with the
// intercept time interceptMillis (an Int64 of Unix milliseconds). pairs and
// interceptMillis mint a fresh expression per call.
func linearRegressionFrag(pairs, interceptMillis func() Frag) Frag {
	pairTs := func() Frag { return Call("tupleElement", BareIdent(regressionPairParam), InlineLit(int64(1))) }
	pairValue := Call("tupleElement", BareIdent(regressionPairParam), InlineLit(int64(2)))
	xs := Call("arrayMap",
		Lambda1(regressionPairParam, Div(
			Call("toFloat64", Sub(ToUnixMillis(pairTs()), interceptMillis())),
			InlineLit(millisPerSecondFloat),
		)),
		pairs())
	ys := Call("arrayMap", Lambda1(regressionPairParam, pairValue), pairs())
	xsRef, ysRef := func() Frag { return BareIdent(regressionXsParam) }, func() Frag { return BareIdent(regressionYsParam) }
	x, y := BareIdent(regressionXParam), BareIdent(regressionYParam)
	xy := Call("arrayMap", func(b *Builder) { b.Lambda([]string{regressionXParam, regressionYParam}, Mul(x, y)) }, xsRef(), ysRef())
	x2 := Call("arrayMap", Lambda1(regressionXParam, Mul(x, x)), xsRef())

	const (
		nParam     = "n"
		sumXParam  = "sx"
		sumYParam  = "sy"
		sumXYParam = "sxy"
		sumX2Param = "sx2"
		slopeParam = "k"
	)
	n, sumX, sumY := BareIdent(nParam), BareIdent(sumXParam), BareIdent(sumYParam)
	covXY := Paren(Sub(BareIdent(sumXYParam), Div(Mul(sumX, sumY), n)))
	varX := Paren(Sub(BareIdent(sumX2Param), Div(Mul(sumX, sumX), n)))
	intercept := Sub(Div(sumY, n), Div(Mul(BareIdent(slopeParam), sumX), n))
	fitted := bindFrag(nParam, Call("toFloat64", Call("length", xsRef())),
		bindFrag(sumXParam, compensatedSumFrag(xsRef()),
			bindFrag(sumYParam, compensatedSumFrag(ysRef()),
				bindFrag(sumXYParam, compensatedSumFrag(xy),
					bindFrag(sumX2Param, compensatedSumFrag(x2),
						bindFrag(slopeParam, Div(covXY, varX),
							Tuple(BareIdent(slopeParam), intercept)))))))

	// The window's first value is bound before the constant-value test reads
	// it, so the test's lambda captures one Float64 rather than the array.
	first := func() Frag { return BareIdent(regressionFirstParam) }
	constant := Call("arrayAll",
		Lambda1(regressionYParam, Eq(BareIdent(regressionYParam), first())),
		Call("arraySlice", ysRef(), InlineLit(int64(2))))
	nan := BareIdent("nan")
	flat := If(Call("isInfinite", first()), Tuple(nan, nan), Tuple(zeroFloat64(), first()))
	return bindFrag(regressionXsParam, xs,
		bindFrag(regressionYsParam, ys,
			bindFrag(regressionFirstParam, Subscript(ysRef(), InlineLit(int64(1))),
				If(constant, flat, fitted))))
}

// predictLinearForecastFrag renders Prometheus's funcPredictLinear over the
// window pairs: the [linearRegressionFrag] fit at the intercept time
// interceptMillis, read horizon seconds past it (intercept + slope·horizon),
// or NaN for a window of fewer than two samples. pairs and interceptMillis
// mint a fresh expression per call.
func predictLinearForecastFrag(pairs, interceptMillis func() Frag, horizon Frag) Frag {
	fit := func() Frag { return linearRegressionFrag(pairs, interceptMillis) }
	slope := Call("tupleElement", fit(), InlineLit(int64(1)))
	intercept := Call("tupleElement", fit(), InlineLit(int64(2)))
	return If(
		Gt(Call("length", pairs()), InlineLit(int64(1))),
		Add(intercept, Mul(slope, horizon)),
		BareIdent("nan"),
	)
}

// Lambda parameter names the grid forecast binds.
const (
	gridStateParam     = "_pg_acc"
	gridStepStateParam = "_pg_st"
	gridSampleTsParam  = "_pg_d"
	gridSampleYParam   = "_pg_v"
	gridAnchorParam    = "_pg_t"
	gridIndexParam     = "i"
)

// Positions in a grid step's fold state: the step's instant in Unix
// milliseconds, then three kahansum.Inc (sum, compensation) pairs, Σx, Σxy
// and Σx² in that order. The instant rides in the state so the fold's lambda
// captures no array.
const (
	gridInstantPos   = 1
	gridSumXPos      = 2
	gridSumXYPos     = 4
	gridSumX2Pos     = 6
	gridStateArity   = 7
	gridCompensation = 1
)

// promPredictLinearGridFrag renders chplan.FnPromPredictLinearGrid(pairs, t,
// start, end, step): for each instant of the step grid, that instant and
// Prometheus's predict_linear over pairs fitted with it as the intercept
// time.
//
// Every grid instant fits the same samples, so the fit runs as one fold over
// the samples whose state holds each step's sums side by side: the samples
// are read once per series rather than once per step, and no step carries
// its own copy of the window. Σy, n and the constant-value test do not
// depend on the intercept time; they are written where no lambda argument
// reaches them, so ClickHouse computes each once per series. Each step's Σx,
// Σxy and Σx² accumulate in sample order with kahansum.Inc's own branches,
// so the slope and intercept at each step are [linearRegressionFrag]'s, bit
// for bit. The expression binds nothing through a one-element arrayMap,
// which would copy every column its body reads.
func promPredictLinearGridFrag(args []chplan.Expr) (Frag, error) {
	if len(args) != promPredictLinearGridArity {
		return nil, fmt.Errorf("%w: %s takes %d arguments, got %d",
			ErrUnsupported, chplan.FnPromPredictLinearGrid, promPredictLinearGridArity, len(args))
	}
	var grid [3]int64
	for i, arg := range args[2:] {
		lit, ok := arg.(*chplan.LitInt)
		if !ok {
			return nil, fmt.Errorf("%w: %s grid argument %d is %T, want an Int64 literal",
				ErrUnsupported, chplan.FnPromPredictLinearGrid, i+1, arg)
		}
		grid[i] = lit.V
	}
	start, end, step := time.Unix(0, grid[0]).UTC(), time.Unix(0, grid[1]).UTC(), time.Duration(grid[2])
	if step <= 0 {
		return nil, fmt.Errorf("%w: %s over a step of %v", ErrUnsupported, chplan.FnPromPredictLinearGrid, step)
	}
	pairs, horizon := args[0], args[1]
	numAnchors := max(chplan.GridAnchors(start, end, step), 1)
	anchors := func() Frag {
		return Call("arrayMap",
			Lambda1(gridIndexParam, newAnchorGrid(step.Nanoseconds(), 0, numAnchors).ahead(
				func(b *Builder) { b.DateTime64Lit(start) }, BareIdent(gridIndexParam),
			)),
			Call("range", InlineLit(int64(0)), InlineLit(numAnchors)))
	}
	values := func() Frag {
		return Call("arrayMap",
			Lambda1(regressionPairParam, Call("tupleElement", BareIdent(regressionPairParam), InlineLit(int64(2)))),
			exprFrag(pairs))
	}
	first := func() Frag { return Subscript(values(), InlineLit(int64(1))) }
	perAnchor := func(body Frag) Frag { return Call("arrayMap", Lambda1(gridAnchorParam, body), anchors()) }
	nan := func() Frag { return BareIdent("nan") }
	constant := Call("arrayAll",
		Lambda1(regressionYParam, Eq(BareIdent(regressionYParam), first())),
		Call("arraySlice", values(), InlineLit(int64(2))))
	// A constant window's fit is slope 0 and its value, read as Prometheus
	// reads every fit: slope·t + intercept.
	flat := If(Call("isInfinite", first()),
		perAnchor(nan()),
		perAnchor(Add(Mul(zeroFloat64(), Paren(exprFrag(horizon))), first())))
	return Call("arrayZip", anchors(),
		If(Gt(Call("length", values()), InlineLit(int64(1))),
			If(constant, flat, gridFitFrag(pairs, horizon, anchors, values)),
			perAnchor(nan()))), nil
}

// gridFitFrag renders, for each instant of anchors, Prometheus's slope·t +
// intercept over pairs (whose values are values) fitted with that instant as
// the intercept time.
func gridFitFrag(pairs, horizon chplan.Expr, anchors, values func() Frag) Frag {
	ref := func(name string) Frag { return BareIdent(name) }
	millis := Call("arrayMap",
		Lambda1(regressionPairParam, ToUnixMillis(Call("tupleElement", BareIdent(regressionPairParam), InlineLit(int64(1))))),
		exprFrag(pairs))
	elem := func(tuple Frag, pos int) Frag { return Call("tupleElement", tuple, InlineLit(int64(pos))) }

	// One sample's kahansum.Inc of inc into each step's (sum, compensation)
	// pair at pos of the step state.
	st := func() Frag { return ref(gridStepStateParam) }
	inc := func(pos int, w Frag) []Frag {
		sum, comp := elem(st(), pos), elem(st(), pos+gridCompensation)
		t := Paren(Add(sum, w))
		sumLarger, incLarger := kahanErrorTerms(w, sum, t)
		return []Frag{t, If(Call("isInfinite", t), zeroFloat64(),
			Add(comp, If(Gte(Call("abs", sum), Call("abs", w)), sumLarger, incLarger)))}
	}
	instant := elem(st(), gridInstantPos)
	x := Paren(Div(Call("toFloat64", Sub(ref(gridSampleTsParam), instant)), InlineLit(millisPerSecondFloat)))
	parts := append(append(append([]Frag{instant}, inc(gridSumXPos, x)...),
		inc(gridSumXYPos, Mul(x, ref(gridSampleYParam)))...),
		inc(gridSumX2Pos, Mul(x, x))...)
	step := Call("arrayMap", Lambda1(gridStepStateParam, Tuple(parts...)), ref(gridStateParam))
	initial := make([]Frag, gridStateArity)
	initial[gridInstantPos-1] = ToUnixMillis(ref(gridAnchorParam))
	for i := gridSumXPos - 1; i < gridStateArity; i++ {
		initial[i] = zeroFloat64()
	}
	sums := Call("arrayFold",
		func(b *Builder) {
			b.Lambda([]string{gridStateParam, gridSampleTsParam, gridSampleYParam}, step)
		},
		millis, values(),
		Call("arrayMap", Lambda1(gridAnchorParam, Tuple(initial...)), anchors()))

	// Each step's sums, as linearRegression reads them once the window is
	// consumed: sum + compensation.
	total := func(pos int) Frag { return Paren(Add(elem(st(), pos), elem(st(), pos+gridCompensation))) }
	n := Call("toFloat64", Call("length", values()))
	sumY, sumX := Paren(compensatedSumFrag(values())), total(gridSumXPos)
	covXY := Paren(Sub(total(gridSumXYPos), Div(Mul(sumX, sumY), n)))
	varX := Paren(Sub(total(gridSumX2Pos), Div(Mul(sumX, sumX), n)))
	slope := Paren(Div(covXY, varX))
	intercept := Paren(Sub(Div(sumY, n), Div(Mul(slope, sumX), n)))
	return Call("arrayMap", Lambda1(gridStepStateParam, Add(Mul(slope, Paren(exprFrag(horizon))), intercept)), sums)
}

// promPredictLinearGridArity is chplan.FnPromPredictLinearGrid's argument
// count: pairs, horizon, and the grid's start, end and step.
const promPredictLinearGridArity = 5

// bindFrag evaluates body with name bound to value, once:
// arrayElement(arrayMap(name -> body, [value]), 1).
func bindFrag(name string, value, body Frag) Frag {
	return Call("arrayElement", Call("arrayMap", Lambda1(name, body), Array(value)), InlineLit(int64(1)))
}
