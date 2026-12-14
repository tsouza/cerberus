package chsql

import (
	"fmt"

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

// promPredictLinearFrag renders chplan.FnPromPredictLinear(pairs, at, t):
// [predictLinearForecastFrag] over pairs with at as the intercept time.
func promPredictLinearFrag(args []chplan.Expr) (Frag, error) {
	if len(args) != promPredictLinearArity {
		return nil, fmt.Errorf("%w: %s takes %d arguments, got %d",
			ErrUnsupported, chplan.FnPromPredictLinear, promPredictLinearArity, len(args))
	}
	pairs, at, horizon := args[0], args[1], args[2]
	return predictLinearForecastFrag(
		func() Frag { return exprFrag(pairs) },
		func() Frag { return ToUnixMillis(exprFrag(at)) },
		exprFrag(horizon),
	), nil
}

// promPredictLinearArity is chplan.FnPromPredictLinear's argument count:
// pairs, intercept instant, horizon.
const promPredictLinearArity = 3

// bindFrag evaluates body with name bound to value, once:
// arrayElement(arrayMap(name -> body, [value]), 1).
func bindFrag(name string, value, body Frag) Frag {
	return Call("arrayElement", Call("arrayMap", Lambda1(name, body), Array(value)), InlineLit(int64(1)))
}
