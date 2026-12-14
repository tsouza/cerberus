package chsql

// linear_regression.go renders Prometheus's linearRegression
// (promql/functions.go), the least-squares fit deriv and predict_linear
// answer from, over the window_pairs array of a windowed-array emit. Every
// floating-point operation is the reference's own, in its order, so the
// slope and intercept are its values bit for bit:
//
//   - x is float64(sample.T - interceptTime) / 1e3: the whole milliseconds
//     between the intercept time and the sample, in seconds;
//   - n, Σx, Σy, Σxy and Σx² accumulate sample by sample in time order, each
//     sum carrying its kahansum.Inc compensation ([kahanIncParts]), and each
//     compensation is added to its sum once the window is consumed;
//   - covXY = Σxy - Σx·Σy/n, varX = Σx² - Σx·Σx/n, slope = covXY/varX,
//     intercept = Σy/n - slope·Σx/n;
//   - a window whose every value equals its first answers slope 0 and that
//     value as intercept, or NaN for both when the value is infinite.

// Lambda parameter names of the regression fold.
const (
	regressionAccParam  = "acc"
	regressionXParam    = "x"
	regressionYParam    = "y"
	regressionPairParam = "p"
)

// millisPerSecondFloat divides whole milliseconds into Prometheus's
// regression x, in seconds.
const millisPerSecondFloat = float64(millisPerSecond)

// regressionSums is the number of compensated sums the fold carries.
const regressionSums = 4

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
	ys := func() Frag { return Call("arrayMap", Lambda1(regressionPairParam, pairValue), pairs()) }

	acc := func(i int64) Frag { return Call("tupleElement", BareIdent(regressionAccParam), InlineLit(i)) }
	x, y := BareIdent(regressionXParam), BareIdent(regressionYParam)
	// Accumulator layout: (Σx, cX, Σy, cY, Σxy, cXY, Σx², cX²).
	incs := []Frag{x, y, Mul(x, y), Mul(x, x)}
	parts := make([]Frag, 0, 2*regressionSums)
	for i, inc := range incs {
		sum, c := kahanIncParts(inc, acc(int64(2*i+1)), acc(int64(2*i+2)))
		parts = append(parts, sum, c)
	}
	initial := make([]Frag, 2*regressionSums)
	for i := range initial {
		initial[i] = zeroFloat64()
	}
	step := func(b *Builder) {
		b.Lambda([]string{regressionAccParam, regressionXParam, regressionYParam}, Call("tuple", parts...))
	}
	folded := func() Frag { return Call("arrayFold", step, xs, ys(), Call("tuple", initial...)) }

	const (
		foldedParam = "s"
		nParam      = "n"
		sumXParam   = "sx"
		sumYParam   = "sy"
		slopeParam  = "k"
	)
	sumOf := func(i int64) Frag {
		s := func(j int64) Frag { return Call("tupleElement", BareIdent(foldedParam), InlineLit(j)) }
		return Paren(Add(s(2*i-1), s(2*i)))
	}
	n, sumX, sumY := BareIdent(nParam), BareIdent(sumXParam), BareIdent(sumYParam)
	covXY := Paren(Sub(sumOf(3), Div(Mul(sumX, sumY), n)))
	varX := Paren(Sub(sumOf(4), Div(Mul(sumX, sumX), n)))
	intercept := Sub(Div(sumY, n), Div(Mul(BareIdent(slopeParam), sumX), n))
	fitted := bindFrag(foldedParam, folded(),
		bindFrag(nParam, Call("toFloat64", Call("length", pairs())),
			bindFrag(sumXParam, sumOf(1),
				bindFrag(sumYParam, sumOf(2),
					bindFrag(slopeParam, Div(covXY, varX),
						Tuple(BareIdent(slopeParam), intercept))))))

	first := func() Frag { return Subscript(ys(), InlineLit(int64(1))) }
	constant := Call("arrayAll",
		Lambda1(regressionYParam, Eq(BareIdent(regressionYParam), first())),
		Call("arraySlice", ys(), InlineLit(int64(2))))
	nan := BareIdent("nan")
	flat := If(Call("isInfinite", first()), Tuple(nan, nan), Tuple(zeroFloat64(), first()))
	return If(constant, flat, fitted)
}

// bindFrag evaluates body with name bound to value, once:
// arrayElement(arrayMap(name -> body, [value]), 1).
func bindFrag(name string, value, body Frag) Frag {
	return Call("arrayElement", Call("arrayMap", Lambda1(name, body), Array(value)), InlineLit(int64(1)))
}
