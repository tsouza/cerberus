package chplan

import (
	"math"
	"strconv"
	"strings"
)

// prom_exponential_bounds.go mirrors how the reference engine reads the
// bounds of a standard exponential bucket (model/histogram/generic.go,
// getBoundExponential): a power of two at a schema at or below zero, and at
// a positive schema the precalculated fraction of exponentialBounds scaled
// by a power of two. A bound computed as base^index instead can land an ULP
// away at a positive schema, and the reference prints every bound, and every
// bucket count interpolated against one, in full (#4804).

// exponentialBounds is the reference's precalculated table of bucket bounds
// in the interval [0.5, 1) for schemas 0 to 8, verbatim.
var exponentialBounds = [][]float64{
	// Schema "0":
	{0.5},
	// Schema 1:
	{0.5, 0.7071067811865475},
	// Schema 2:
	{0.5, 0.5946035575013605, 0.7071067811865475, 0.8408964152537144},
	// Schema 3:
	{
		0.5, 0.5452538663326288, 0.5946035575013605, 0.6484197773255048,
		0.7071067811865475, 0.7711054127039704, 0.8408964152537144, 0.9170040432046711,
	},
	// Schema 4:
	{
		0.5, 0.5221368912137069, 0.5452538663326288, 0.5693943173783458,
		0.5946035575013605, 0.620928906036742, 0.6484197773255048, 0.6771277734684463,
		0.7071067811865475, 0.7384130729697496, 0.7711054127039704, 0.805245165974627,
		0.8408964152537144, 0.8781260801866495, 0.9170040432046711, 0.9576032806985735,
	},
	// Schema 5:
	{
		0.5, 0.5109485743270583, 0.5221368912137069, 0.5335702003384117,
		0.5452538663326288, 0.5571933712979462, 0.5693943173783458, 0.5818624293887887,
		0.5946035575013605, 0.6076236799902344, 0.620928906036742, 0.6345254785958666,
		0.6484197773255048, 0.6626183215798706, 0.6771277734684463, 0.6919549409819159,
		0.7071067811865475, 0.7225904034885232, 0.7384130729697496, 0.7545822137967112,
		0.7711054127039704, 0.7879904225539431, 0.805245165974627, 0.8228777390769823,
		0.8408964152537144, 0.8593096490612387, 0.8781260801866495, 0.8973545375015533,
		0.9170040432046711, 0.9370838170551498, 0.9576032806985735, 0.9785720620876999,
	},
	// Schema 6:
	{
		0.5, 0.5054446430258502, 0.5109485743270583, 0.5165124395106142,
		0.5221368912137069, 0.5278225891802786, 0.5335702003384117, 0.5393803988785598,
		0.5452538663326288, 0.5511912916539204, 0.5571933712979462, 0.5632608093041209,
		0.5693943173783458, 0.5755946149764913, 0.5818624293887887, 0.5881984958251406,
		0.5946035575013605, 0.6010783657263515, 0.6076236799902344, 0.6142402680534349,
		0.620928906036742, 0.6276903785123455, 0.6345254785958666, 0.6414350080393891,
		0.6484197773255048, 0.6554806057623822, 0.6626183215798706, 0.6698337620266515,
		0.6771277734684463, 0.6845012114872953, 0.6919549409819159, 0.6994898362691555,
		0.7071067811865475, 0.7148066691959849, 0.7225904034885232, 0.7304588970903234,
		0.7384130729697496, 0.7464538641456323, 0.7545822137967112, 0.762799075372269,
		0.7711054127039704, 0.7795022001189185, 0.7879904225539431, 0.7965710756711334,
		0.805245165974627, 0.8140137109286738, 0.8228777390769823, 0.8318382901633681,
		0.8408964152537144, 0.8500531768592616, 0.8593096490612387, 0.8686669176368529,
		0.8781260801866495, 0.8876882462632604, 0.8973545375015533, 0.9071260877501991,
		0.9170040432046711, 0.9269895625416926, 0.9370838170551498, 0.9472879907934827,
		0.9576032806985735, 0.9680308967461471, 0.9785720620876999, 0.9892280131939752,
	},
	// Schema 7:
	{
		0.5, 0.5027149505564014, 0.5054446430258502, 0.5081891574554764,
		0.5109485743270583, 0.5137229745593818, 0.5165124395106142, 0.5193170509806894,
		0.5221368912137069, 0.5249720429003435, 0.5278225891802786, 0.5306886136446309,
		0.5335702003384117, 0.5364674337629877, 0.5393803988785598, 0.5423091811066545,
		0.5452538663326288, 0.5482145409081883, 0.5511912916539204, 0.5541842058618393,
		0.5571933712979462, 0.5602188762048033, 0.5632608093041209, 0.5663192597993595,
		0.5693943173783458, 0.572486072215902, 0.5755946149764913, 0.5787200368168754,
		0.5818624293887887, 0.585021884841625, 0.5881984958251406, 0.5913923554921704,
		0.5946035575013605, 0.5978321960199137, 0.6010783657263515, 0.6043421618132907,
		0.6076236799902344, 0.6109230164863786, 0.6142402680534349, 0.6175755319684665,
		0.620928906036742, 0.6243004885946023, 0.6276903785123455, 0.6310986751971253,
		0.6345254785958666, 0.637970889198196, 0.6414350080393891, 0.6449179367033329,
		0.6484197773255048, 0.6519406325959679, 0.6554806057623822, 0.659039800633032,
		0.6626183215798706, 0.6662162735415805, 0.6698337620266515, 0.6734708931164728,
		0.6771277734684463, 0.6808045103191123, 0.6845012114872953, 0.688217985377265,
		0.6919549409819159, 0.6957121878859629, 0.6994898362691555, 0.7032879969095076,
		0.7071067811865475, 0.7109463010845827, 0.7148066691959849, 0.718687998724491,
		0.7225904034885232, 0.7265139979245261, 0.7304588970903234, 0.7344252166684908,
		0.7384130729697496, 0.7424225829363761, 0.7464538641456323, 0.7505070348132126,
		0.7545822137967112, 0.7586795205991071, 0.762799075372269, 0.7669409989204777,
		0.7711054127039704, 0.7752924388424999, 0.7795022001189185, 0.7837348199827764,
		0.7879904225539431, 0.7922691326262467, 0.7965710756711334, 0.8008963778413465,
		0.805245165974627, 0.8096175675974316, 0.8140137109286738, 0.8184337248834821,
		0.8228777390769823, 0.8273458838280969, 0.8318382901633681, 0.8363550898207981,
		0.8408964152537144, 0.8454623996346523, 0.8500531768592616, 0.8546688815502312,
		0.8593096490612387, 0.8639756154809185, 0.8686669176368529, 0.8733836930995842,
		0.8781260801866495, 0.8828942179666361, 0.8876882462632604, 0.8925083056594671,
		0.8973545375015533, 0.9022270839033115, 0.9071260877501991, 0.9120516927035263,
		0.9170040432046711, 0.9219832844793128, 0.9269895625416926, 0.9320230241988943,
		0.9370838170551498, 0.9421720895161669, 0.9472879907934827, 0.9524316709088368,
		0.9576032806985735, 0.9628029718180622, 0.9680308967461471, 0.9732872087896164,
		0.9785720620876999, 0.9838856116165875, 0.9892280131939752, 0.9945994234836328,
	},
	// Schema 8:
	{
		0.5, 0.5013556375251013, 0.5027149505564014, 0.5040779490592088,
		0.5054446430258502, 0.5068150424757447, 0.5081891574554764, 0.509566998038869,
		0.5109485743270583, 0.5123338964485679, 0.5137229745593818, 0.5151158188430205,
		0.5165124395106142, 0.5179128468009786, 0.5193170509806894, 0.520725062344158,
		0.5221368912137069, 0.5235525479396449, 0.5249720429003435, 0.526395386502313,
		0.5278225891802786, 0.5292536613972564, 0.5306886136446309, 0.5321274564422321,
		0.5335702003384117, 0.5350168559101208, 0.5364674337629877, 0.5379219445313954,
		0.5393803988785598, 0.5408428074966075, 0.5423091811066545, 0.5437795304588847,
		0.5452538663326288, 0.5467321995364429, 0.5482145409081883, 0.549700901315111,
		0.5511912916539204, 0.5526857228508706, 0.5541842058618393, 0.5556867516724088,
		0.5571933712979462, 0.5587040757836845, 0.5602188762048033, 0.5617377836665098,
		0.5632608093041209, 0.564787964283144, 0.5663192597993595, 0.5678547070789026,
		0.5693943173783458, 0.5709381019847808, 0.572486072215902, 0.5740382394200894,
		0.5755946149764913, 0.5771552102951081, 0.5787200368168754, 0.5802891060137493,
		0.5818624293887887, 0.5834400184762408, 0.585021884841625, 0.5866080400818185,
		0.5881984958251406, 0.5897932637314379, 0.5913923554921704, 0.5929957828304968,
		0.5946035575013605, 0.5962156912915756, 0.5978321960199137, 0.5994530835371903,
		0.6010783657263515, 0.6027080545025619, 0.6043421618132907, 0.6059806996384005,
		0.6076236799902344, 0.6092711149137041, 0.6109230164863786, 0.6125793968185725,
		0.6142402680534349, 0.6159056423670379, 0.6175755319684665, 0.6192499490999082,
		0.620928906036742, 0.622612415087629, 0.6243004885946023, 0.6259931389331581,
		0.6276903785123455, 0.6293922197748583, 0.6310986751971253, 0.6328097572894031,
		0.6345254785958666, 0.6362458516947014, 0.637970889198196, 0.6397006037528346,
		0.6414350080393891, 0.6431741147730128, 0.6449179367033329, 0.6466664866145447,
		0.6484197773255048, 0.6501778216898253, 0.6519406325959679, 0.6537082229673385,
		0.6554806057623822, 0.6572577939746774, 0.659039800633032, 0.6608266388015788,
		0.6626183215798706, 0.6644148621029772, 0.6662162735415805, 0.6680225691020727,
		0.6698337620266515, 0.6716498655934177, 0.6734708931164728, 0.6752968579460171,
		0.6771277734684463, 0.6789636531064505, 0.6808045103191123, 0.6826503586020058,
		0.6845012114872953, 0.6863570825438342, 0.688217985377265, 0.690083933630119,
		0.6919549409819159, 0.6938310211492645, 0.6957121878859629, 0.6975984549830999,
		0.6994898362691555, 0.7013863456101023, 0.7032879969095076, 0.7051948041086352,
		0.7071067811865475, 0.7090239421602076, 0.7109463010845827, 0.7128738720527471,
		0.7148066691959849, 0.7167447066838943, 0.718687998724491, 0.7206365595643126,
		0.7225904034885232, 0.7245495448210174, 0.7265139979245261, 0.7284837772007218,
		0.7304588970903234, 0.7324393720732029, 0.7344252166684908, 0.7364164454346837,
		0.7384130729697496, 0.7404151139112358, 0.7424225829363761, 0.7444354947621984,
		0.7464538641456323, 0.7484777058836176, 0.7505070348132126, 0.7525418658117031,
		0.7545822137967112, 0.7566280937263048, 0.7586795205991071, 0.7607365094544071,
		0.762799075372269, 0.7648672334736434, 0.7669409989204777, 0.7690203869158282,
		0.7711054127039704, 0.7731960915705107, 0.7752924388424999, 0.7773944698885442,
		0.7795022001189185, 0.7816156449856788, 0.7837348199827764, 0.7858597406461707,
		0.7879904225539431, 0.7901268813264122, 0.7922691326262467, 0.7944171921585818,
		0.7965710756711334, 0.7987307989543135, 0.8008963778413465, 0.8030678282083853,
		0.805245165974627, 0.8074284071024302, 0.8096175675974316, 0.8118126635086642,
		0.8140137109286738, 0.8162207259936375, 0.8184337248834821, 0.820652723822003,
		0.8228777390769823, 0.8251087869603088, 0.8273458838280969, 0.8295890460808079,
		0.8318382901633681, 0.8340936325652911, 0.8363550898207981, 0.8386226785089391,
		0.8408964152537144, 0.8431763167241966, 0.8454623996346523, 0.8477546807446661,
		0.8500531768592616, 0.8523579048290255, 0.8546688815502312, 0.8569861239649629,
		0.8593096490612387, 0.8616394738731368, 0.8639756154809185, 0.8663180910111553,
		0.8686669176368529, 0.871022112577578, 0.8733836930995842, 0.8757516765159389,
		0.8781260801866495, 0.8805069215187917, 0.8828942179666361, 0.8852879870317771,
		0.8876882462632604, 0.890095013257712, 0.8925083056594671, 0.8949281411607002,
		0.8973545375015533, 0.8997875124702672, 0.9022270839033115, 0.9046732696855155,
		0.9071260877501991, 0.909585556079304, 0.9120516927035263, 0.9145245157024483,
		0.9170040432046711, 0.9194902933879467, 0.9219832844793128, 0.9244830347552253,
		0.9269895625416926, 0.92950288621441, 0.9320230241988943, 0.9345499949706191,
		0.9370838170551498, 0.93962450902828, 0.9421720895161669, 0.9447265771954693,
		0.9472879907934827, 0.9498563490882775, 0.9524316709088368, 0.9550139751351947,
		0.9576032806985735, 0.9601996065815236, 0.9628029718180622, 0.9654133954938133,
		0.9680308967461471, 0.9706554947643201, 0.9732872087896164, 0.9759260581154889,
		0.9785720620876999, 0.9812252401044634, 0.9838856116165875, 0.9865531961276168,
		0.9892280131939752, 0.9919100824251095, 0.9945994234836328, 0.9972960560854698,
	},
}

// exponentialBucketRadix is the radix of the standard exponential bucket
// boundaries: at scale n every boundary is 2^(k·2^-n).
const exponentialBucketRadix = 2

// Reference constants of getBoundExponential.
const (
	// maxExponentialSchema is the finest schema the reference defines
	// bounds for. OTel can store a finer scale, which no Prometheus
	// histogram carries; such a bound reads as base^index.
	maxExponentialSchema = 8
	// lowestBoundFraction is the first fraction of every schema's row.
	lowestBoundFraction = 0.5
	// overflowBoundExponent is the power of two the upper bound of the last
	// bucket counting regular numbers would be; the reference reads that
	// bound as math.MaxFloat64 rather than +Inf.
	overflowBoundExponent = 1024
)

// ExponentialBucketBound returns the bound the reference gives index idx at
// schema: the upper bound of bucket idx and the lower bound of bucket idx+1
// of a positive ladder, mirrored for a negative one. An OTel bucket i of a
// ladder at offset o is the reference's bucket o+i+1.
func ExponentialBucketBound(idx, schema int32) float64 {
	switch {
	// Schema 0 could take either branch: its only fraction is 0.5, and
	// Ldexp(0.5, idx+1) is Ldexp(1, idx), with the overflow index giving
	// MaxFloat64 on both. `schema <= 0` answers the same for every index
	// (prom_exponential_bounds_mutation_test.go).
	case schema < 0:
		exp := int(idx) << -schema
		if exp == overflowBoundExponent {
			return math.MaxFloat64
		}
		return math.Ldexp(1, exp)
	case schema > maxExponentialSchema:
		return math.Pow(math.Pow(exponentialBucketRadix, math.Pow(exponentialBucketRadix, -float64(schema))), float64(idx))
	}
	frac := exponentialBounds[schema][idx&((1<<schema)-1)]
	exp := (int(idx) >> schema) + 1
	if frac == lowestBoundFraction && exp == overflowBoundExponent+1 {
		return math.MaxFloat64
	}
	return math.Ldexp(frac, exp)
}

// ExponentialBoundsTableExpr is exponentialBounds flattened into one array,
// schema by schema, so the row of schema s starts at position 2^s (1-based).
// Each element is its fraction's IEEE-754 bit pattern, which
// [ExponentialBoundExpr] reinterprets once it has picked the one it reads.
// The table travels as one bound string cast to Array(UInt64): ClickHouse
// analyses the one string literal once, where an array of Float64 literals
// would be hundreds of nodes it folds one by one. It is a constant to every
// query analyzer; a function mapped over it is not one to the legacy
// analyzer, which would compute, and hold, the whole table for every row.
func ExponentialBoundsTableExpr() Expr {
	return pxCall(FnCast, &LitString{V: exponentialBoundBitsLiteral}, &LitString{V: exponentialBoundBitsType})
}

// exponentialBoundBitsType is the type exponentialBoundBitsLiteral is cast to.
const exponentialBoundBitsType = "Array(UInt64)"

// exponentialBoundBitsLiteral is the text of every exponentialBounds
// fraction's bit pattern, schema by schema, as ClickHouse parses an
// Array(UInt64).
var exponentialBoundBitsLiteral = func() string {
	var bits []string
	for _, row := range exponentialBounds {
		for _, frac := range row {
			bits = append(bits, strconv.FormatUint(math.Float64bits(frac), 10))
		}
	}
	return "[" + strings.Join(bits, ",") + "]"
}()

// ExponentialBoundsExpr is the array of the bounds ([ExponentialBoundExpr])
// at each of indices, at the scale column scale, read in one map whose
// lambda reads the fraction table as a constant. Each index is read once,
// where an [ExponentialBoundExpr] over it would read it a dozen times, and
// no array column is captured, which ClickHouse would copy per element.
func ExponentialBoundsExpr(indices []Expr, scale func() Expr) Expr {
	return pxCall(FnArrayMap, ExponentialBoundLambda(scale), pxCall(FnArray, indices...))
}

// ExponentialBoundLambda is the lambda [ExponentialBoundsExpr] maps over its
// indices: one index to its bound ([ExponentialBoundExpr]) at the scale
// column scale, reading the fraction table as a constant.
func ExponentialBoundLambda(scale func() Expr) *Lambda {
	const indexParam = "_eb_i"
	return &Lambda{Params: []string{indexParam}, Body: ExponentialBoundExpr(func() Expr { return pxBare(indexParam) }, scale, ExponentialBoundsTableExpr())}
}

// IEEE-754 binary64 layout, for the exact powers of two and the frexp of
// the SQL mirrors below.
const (
	float64MantissaBits  = 52
	float64ExponentMask  = 0x7FF
	float64ExponentBias  = 1023
	float64MantissaMask  = 1<<float64MantissaBits - 1
	float64MinNormalExp  = 1 - float64ExponentBias
	float64MaxNormalExp  = float64ExponentBias
	frexpFractionBits    = (float64ExponentBias - 1) << float64MantissaBits
	frexpExponentOffset  = float64ExponentBias - 1
	frexpSubnormalFactor = 1 << float64MantissaBits
	// float64Radix is the base of binary64's exponent: multiplying by it
	// moves a value one exponent up, exactly.
	float64Radix = 2
)

// exactPow2Expr is 2^e for the Int64 exponent e: exact for every e from
// float64MinNormalExp to float64MaxNormalExp, the binary64 whose exponent
// field is e over a zero mantissa. Outside that range it falls back to
// pow, whose 2^e is +Inf above it, and below it the subnormal power of two
// down to 2^-1074 and 0 under that, each the correctly rounded 2^e.
func exactPow2Expr(e func() Expr) Expr {
	normal := pxAnd(pxBin(OpGe, e(), pxInt(float64MinNormalExp)), pxBin(OpLe, e(), pxInt(float64MaxNormalExp)))
	bits := pxCall(FnBitShiftLeft, pxCall(FnToUInt64, pxAdd(e(), pxInt(float64ExponentBias))), pxInt(float64MantissaBits))
	return pxCall(FnIf, normal, pxCall(FnReinterpretAsFloat64, bits), pxPow(pxLit(exponentialBucketRadix), pxFloat(e())))
}

// exactLdexpExpr is Go's math.Ldexp(frac, e) for frac in [0.5, 1) and the
// Int64 exponent e, bit for bit: frac * 2^e rounded once. Below
// float64MaxNormalExp+1 it is frac times [exactPow2Expr]'s 2^e, exact while
// the product is normal and rounded once where it is subnormal. At
// float64MaxNormalExp+1, where 2^e itself overflows but frac * 2^e does
// not, it is 2·frac, exact, times 2^(e-1); above it, +Inf, as Ldexp's
// overflow is.
func exactLdexpExpr(frac, e func() Expr) Expr {
	pastNormal := pxBin(OpGt, e(), pxInt(float64MaxNormalExp))
	doubled := pxMul(pxMul(frac(), pxLit(float64Radix)), exactPow2Expr(func() Expr { return pxSub(e(), pxInt(1)) }))
	return pxCall(FnIf, pastNormal, doubled, pxMul(frac(), exactPow2Expr(e)))
}

// Names the bindings of ExponentialBoundExpr give its intermediate values:
// a coarse schema's power of two, and a fine schema's fraction, read out of
// the table, and its exponent.
const (
	boundCoarseExpParam = "_eb_m"
	boundFractionParam  = "_eb_f"
	boundFineExpParam   = "_eb_e"
)

// ExponentialBoundExpr renders ExponentialBucketBound over the Int64 index
// idx and the scale column scale, reading the fractions' bits from table,
// a column holding ExponentialBoundsTableExpr. idx and scale mint a fresh
// expression per call.
//
// It equals ExponentialBucketBound bit for bit at every index of every
// schema up to maxExponentialSchema, the topmost buckets included; a finer
// schema reads base^index in both.
//
// ClickHouse evaluates every branch over every row, so each branch's shift
// amounts are clamped into the range that branch reads: a coarse schema's
// negated schema, a fine schema's schema up to 8.
func ExponentialBoundExpr(idx, scale func() Expr, table Expr) Expr {
	schema := func() Expr { return pxCall(FnToInt64, scale()) }
	one := func() Expr { return pxCall(FnToInt64, pxInt(1)) }
	coarseShift := func() Expr { return pxCall(FnGreatest, pxInt(0), pxSub(pxInt(0), schema())) }
	fineShift := func() Expr {
		return pxCall(FnLeast, pxCall(FnGreatest, pxInt(0), schema()), pxInt(maxExponentialSchema))
	}
	coarseExp := func() Expr { return pxBare(boundCoarseExpParam) }
	coarse := BindExpr(boundCoarseExpParam, pxMul(idx(), pxCall(FnBitShiftLeft, one(), coarseShift())),
		pxCall(FnIf,
			pxBin(OpEq, coarseExp(), pxInt(overflowBoundExponent)),
			pxLit(math.MaxFloat64),
			exactPow2Expr(coarseExp)))
	rowStart := func() Expr { return pxCall(FnBitShiftLeft, one(), fineShift()) }
	// The fraction and the exponent are each computed once and bound, so the
	// table appears once in the expression and every comparison and power of
	// two reads a lambda parameter.
	frac := func() Expr { return pxBare(boundFractionParam) }
	fineExp := func() Expr { return pxBare(boundFineExpParam) }
	fine := bindValues([]string{boundFractionParam, boundFineExpParam}, []Expr{
		pxCall(FnReinterpretAsFloat64, pxCall(FnArrayElement, table, pxAdd(rowStart(), pxCall(FnBitAnd, idx(), pxSub(rowStart(), pxInt(1)))))),
		pxAdd(pxCall(FnBitShiftRight, idx(), fineShift()), pxInt(1)),
	}, pxCall(FnIf,
		pxAnd(pxBin(OpEq, frac(), pxLit(lowestBoundFraction)), pxBin(OpEq, fineExp(), pxInt(overflowBoundExponent+1))),
		pxLit(math.MaxFloat64),
		exactLdexpExpr(frac, fineExp)))
	finer := pxPow(pxPow(pxLit(exponentialBucketRadix), pxPow(pxLit(exponentialBucketRadix), pxSub(pxLit(0), pxFloat(scale())))), pxFloat(idx()))
	return pxCall(FnMultiIf,
		pxBin(OpLt, schema(), pxInt(0)), coarse,
		pxBin(OpGt, schema(), pxInt(maxExponentialSchema)), finer,
		fine)
}

// Constants of Go's math.Log on amd64 (log_amd64.s, the same algorithm as
// log.go), which math.Log2 calls.
const (
	goLogHalfSqrt2 = 7.07106781186547524401e-01
	goLogLn2Hi     = 6.93147180369123816490e-01
	goLogLn2Lo     = 1.90821492927058770002e-10
	goLogL1        = 6.666666666666735130e-01
	goLogL2        = 3.999999999940941908e-01
	goLogL3        = 2.857142874366239149e-01
	goLogL4        = 2.222219843214978396e-01
	goLogL5        = 1.818357216161805012e-01
	goLogL6        = 1.531383769920937332e-01
	goLogL7        = 1.479819860511658591e-01
	goLogInvLn2    = 1 / math.Ln2
	goLogHalf      = 0.5
	goLogTwo       = 2
)

// Names the bindings of GoLog2Expr give its intermediate values.
const (
	log2ArgParam   = "_lg_x"
	log2BitsParam  = "_lg_b"
	log2ExpParam   = "_lg_e"
	log2FracParam  = "_lg_f"
	log2ShiftParam = "_lg_r"
	log2KParam     = "_lg_k"
	log2SParam     = "_lg_s"
)

// GoLog2Expr is Go's math.Log2 of the non-negative Float64 x, computed in
// ClickHouse with the same IEEE-754 operations in the same order as the
// reference's own call, so an interpolation against it lands on the
// reference's value bit for bit: frexp, an exact answer for a power of
// two, and otherwise math.Log of the fraction times 1/Ln2 plus the
// exponent. A zero, infinite or NaN x reads ClickHouse's log2, whose
// -Inf / +Inf / NaN there agree with Go's.
//
// Every intermediate value read more than once is bound ([bindValues]): x
// ([bindUnlessIdent]), the bits of its normalised value, frexp's exponent
// and fraction, the shifted fraction r with its exponent adjustment k, and
// math.Log's s. A value written out at each read is analysed by ClickHouse
// once per read, and the analysis of these mirrors is most of what a
// native-histogram quantile costs ClickHouse to plan.
func GoLog2Expr(x Expr) Expr {
	return bindUnlessIdent(log2ArgParam, x, func(arg func() Expr) Expr {
		subnormal := func() Expr {
			return pxBin(OpLt, arg(), pxLit(math.SmallestNonzeroFloat64*frexpSubnormalFactor))
		}
		normalized := pxCall(FnIf, subnormal(), pxMul(arg(), pxLit(frexpSubnormalFactor)), arg())
		bits := func() Expr { return pxBare(log2BitsParam) }
		frexpExp := pxFloat(pxAdd(
			pxSub(pxCall(FnToInt64, pxCall(FnBitAnd, pxCall(FnBitShiftRight, bits(), pxInt(float64MantissaBits)), pxInt(float64ExponentMask))), pxInt(frexpExponentOffset)),
			pxCall(FnIf, subnormal(), pxInt(-float64MantissaBits), pxInt(0)),
		))
		frexpFrac := pxCall(FnReinterpretAsFloat64, pxAdd(pxCall(FnBitAnd, bits(), pxInt(float64MantissaMask)), pxInt(frexpFractionBits)))
		exp := func() Expr { return pxBare(log2ExpParam) }
		f := func() Expr { return pxBare(log2FracParam) }
		low := func() Expr { return pxBin(OpLt, f(), pxLit(goLogHalfSqrt2)) }
		r := func() Expr { return pxBare(log2ShiftParam) }
		k := func() Expr { return pxBare(log2KParam) }
		s := func() Expr { return pxBare(log2SParam) }
		s2 := func() Expr { return pxMul(s(), s()) }
		s4 := func() Expr { return pxMul(s2(), s2()) }
		t1 := pxMul(s2(), pxAdd(pxLit(goLogL1), pxMul(s4(), pxAdd(pxLit(goLogL3), pxMul(s4(), pxAdd(pxLit(goLogL5), pxMul(s4(), pxLit(goLogL7))))))))
		t2 := pxMul(s4(), pxAdd(pxLit(goLogL2), pxMul(s4(), pxAdd(pxLit(goLogL4), pxMul(s4(), pxLit(goLogL6))))))
		hfsq := func() Expr { return pxMul(pxMul(pxLit(goLogHalf), r()), r()) }
		log := pxSub(pxMul(k(), pxLit(goLogLn2Hi)),
			pxSub(pxSub(hfsq(), pxAdd(pxMul(s(), pxAdd(hfsq(), pxAdd(t1, t2))), pxMul(k(), pxLit(goLogLn2Lo)))), r()))
		shifted := pxSub(pxCall(FnIf, low(), pxMul(f(), pxLit(goLogTwo)), f()), pxLit(1))
		poly := bindValues([]string{log2ShiftParam, log2KParam}, []Expr{shifted, pxCall(FnIf, low(), pxLit(-1), pxLit(0))},
			BindExpr(log2SParam, pxDiv(r(), pxAdd(pxLit(goLogTwo), r())),
				pxAdd(pxMul(log, pxLit(goLogInvLn2)), exp())))
		special := pxOr(pxOr(pxBin(OpEq, arg(), pxLit(0)), pxCall(FnIsInfinite, arg())), pxCall(FnIsNaN, arg()))
		return BindExpr(log2BitsParam, pxCall(FnReinterpretAsUInt64, normalized),
			bindValues([]string{log2ExpParam, log2FracParam}, []Expr{frexpExp, frexpFrac},
				pxCall(FnMultiIf,
					special, pxCall(FnLog2, arg()),
					pxBin(OpEq, f(), pxLit(goLogHalf)), pxSub(exp(), pxLit(1)),
					poly)))
	})
}

// bindUnlessIdent renders body over x: read directly when x is a column or
// an identifier, which costs nothing to repeat, and otherwise bound once to
// name ([BindExpr]).
func bindUnlessIdent(name string, x Expr, body func(x func() Expr) Expr) Expr {
	switch v := x.(type) {
	case *ColumnRef:
		return body(func() Expr { return CloneExpr(v) })
	case *BareIdent:
		return body(func() Expr { return pxBare(v.Name) })
	}
	return BindExpr(name, x, body(func() Expr { return pxBare(name) }))
}

// BindExpr evaluates body with name bound to value, once:
// arrayElement(arrayMap(name -> body, [value]), 1).
func BindExpr(name string, value, body Expr) Expr {
	return bindValues([]string{name}, []Expr{value}, body)
}

// bindValues evaluates body with each of names bound to the value at the
// same position, once: arrayElement(arrayMap((n1, …) -> body, [v1], …), 1).
func bindValues(names []string, values []Expr, body Expr) Expr {
	args := make([]Expr, 0, len(values)+1)
	args = append(args, &Lambda{Params: names, Body: body})
	for _, value := range values {
		args = append(args, pxCall(FnArray, value))
	}
	return pxCall(FnArrayElement, pxCall(FnArrayMap, args...), pxInt(1))
}

// px* are terse constructors for the expression trees the mirrors above
// build.
func pxBare(name string) Expr         { return &BareIdent{Name: name} }
func pxLit(v float64) Expr            { return &LitFloat{V: v} }
func pxInt(v int64) Expr              { return &LitInt{V: v} }
func pxCall(fn Fn, args ...Expr) Expr { return &FuncCall{Fn: fn, Args: args} }
func pxFloat(e Expr) Expr             { return pxCall(FnToFloat64, e) }
func pxBin(op BinaryOp, l, r Expr) Expr {
	return &Binary{Op: op, Left: l, Right: r}
}
func pxAdd(l, r Expr) Expr { return pxBin(OpAdd, l, r) }
func pxSub(l, r Expr) Expr { return pxBin(OpSub, l, r) }
func pxMul(l, r Expr) Expr { return pxBin(OpMul, l, r) }
func pxDiv(l, r Expr) Expr { return pxBin(OpDiv, l, r) }
func pxOr(l, r Expr) Expr  { return pxBin(OpOr, l, r) }
func pxAnd(l, r Expr) Expr { return pxBin(OpAnd, l, r) }
func pxPow(l, r Expr) Expr { return pxCall(FnPow, l, r) }

// Constants of Go's math.Exp2 (exp.go: exp2 and expmulti, the pure-Go
// implementation amd64 runs).
const (
	goExp2Ln2Hi     = 6.93147180369123816490e-01
	goExp2Ln2Lo     = 1.90821492927058770002e-10
	goExp2Overflow  = 1.0239999999999999e+03
	goExp2Underflow = -1.0740e+03
	goExp2P1        = 1.66666666666666657415e-01
	goExp2P2        = -2.77777777770155933842e-03
	goExp2P3        = 6.61375632143793436117e-05
	goExp2P4        = -1.65339022054652515390e-06
	goExp2P5        = 4.13813679705723846039e-08
	goExp2Round     = 0.5
	goExp2Two       = 2
)

// Names the bindings of GoExp2Expr give its intermediate values.
const (
	exp2ArgParam     = "_ex_x"
	exp2ReducedParam = "_ex_v"
	exp2KParam       = "_ex_k"
	exp2HiParam      = "_ex_h"
	exp2LoParam      = "_ex_l"
	exp2RParam       = "_ex_r"
	exp2CParam       = "_ex_c"
	exp2YParam       = "_ex_y"
)

// GoExp2Expr is Go's math.Exp2 of the Float64 x, computed in ClickHouse
// with the same IEEE-754 operations in the same order: the argument
// reduced to x = k + t with k the nearest integer, e^(t·ln 2) by the
// reference's rational approximation, and the result scaled by 2^k as
// math.Ldexp does. NaN answers NaN, anything above the overflow threshold
// +Inf and anything below the underflow threshold 0. The reduction reads a
// finite in-range stand-in for every other x, so no integer conversion ever
// sees a NaN or an infinity. As in [GoLog2Expr], every value read more than
// once is bound: x, its in-range stand-in, k, the reduced argument's high
// and low parts, r = hi - lo, the rational approximation's c, and the
// unscaled result y.
func GoExp2Expr(x Expr) Expr {
	return bindUnlessIdent(exp2ArgParam, x, func(arg func() Expr) Expr {
		inRange := pxAnd(pxBin(OpLe, arg(), pxLit(goExp2Overflow)), pxBin(OpGe, arg(), pxLit(goExp2Underflow)))
		reduced := func() Expr { return pxBare(exp2ReducedParam) }
		k := pxCall(FnMultiIf,
			pxBin(OpGt, reduced(), pxLit(0)), pxCall(FnToInt64, pxAdd(reduced(), pxLit(goExp2Round))),
			pxBin(OpLt, reduced(), pxLit(0)), pxCall(FnToInt64, pxSub(reduced(), pxLit(goExp2Round))),
			pxCall(FnToInt64, pxInt(0)))
		kk := func() Expr { return pxBare(exp2KParam) }
		t := func() Expr { return pxSub(reduced(), pxFloat(kk())) }
		hi := func() Expr { return pxBare(exp2HiParam) }
		lo := func() Expr { return pxBare(exp2LoParam) }
		r := func() Expr { return pxBare(exp2RParam) }
		tt := func() Expr { return pxMul(r(), r()) }
		c := func() Expr { return pxBare(exp2CParam) }
		y := func() Expr { return pxBare(exp2YParam) }
		poly := pxMul(tt(), pxAdd(pxLit(goExp2P1), pxMul(tt(), pxAdd(pxLit(goExp2P2), pxMul(tt(), pxAdd(pxLit(goExp2P3), pxMul(tt(), pxAdd(pxLit(goExp2P4), pxMul(tt(), pxLit(goExp2P5))))))))))
		// math.Ldexp(y, k): y lies in (0.7, 1.5), so y·2^k is exact whenever
		// 2^k and the product are normal, and rounds once, as Ldexp does, when
		// the product is subnormal. A k one past the largest normal exponent
		// scales by 2·2^(k-1), whose first factor is exact.
		beyond := pxBin(OpGt, kk(), pxInt(float64MaxNormalExp))
		scaled := pxCall(FnIf, beyond,
			pxMul(pxMul(y(), pxLit(goExp2Two)), exactPow2Expr(func() Expr { return pxSub(kk(), pxInt(1)) })),
			pxMul(y(), exactPow2Expr(kk)))
		finite := BindExpr(exp2ReducedParam, pxCall(FnIf, inRange, arg(), pxLit(0)),
			BindExpr(exp2KParam, k,
				bindValues([]string{exp2HiParam, exp2LoParam}, []Expr{pxMul(t(), pxLit(goExp2Ln2Hi)), pxMul(pxSub(pxLit(0), t()), pxLit(goExp2Ln2Lo))},
					BindExpr(exp2RParam, pxSub(hi(), lo()),
						BindExpr(exp2CParam, pxSub(r(), poly),
							BindExpr(exp2YParam, pxSub(pxLit(1), pxSub(pxSub(lo(), pxDiv(pxMul(r(), c()), pxSub(pxLit(goExp2Two), c()))), hi())),
								scaled))))))
		return pxCall(FnMultiIf,
			pxCall(FnIsNaN, arg()), arg(),
			pxBin(OpGt, arg(), pxLit(goExp2Overflow)), pxLit(math.Inf(1)),
			pxBin(OpLt, arg(), pxLit(goExp2Underflow)), pxLit(0),
			finite)
	})
}

// ExponentialInterpolationExpr is the reference's exponential
// interpolation inside the standard exponential bucket between the bounds
// lower and upper: Exp2(log2(lower) + (log2(upper) - log2(lower))·fraction),
// each log2 and the Exp2 computed as Go computes them. A positive bucket's
// quantile reads it at the bucket's fraction; a negative bucket's is its
// negation read at one minus the fraction, over the bucket's absolute
// bounds. lower and upper are read once each.
func ExponentialInterpolationExpr(lower, upper, fraction Expr) Expr {
	const (
		logArgParam = "_ip_x"
		logsParam   = "_ip_l"
		lowerAt     = 1
		upperAt     = 2
	)
	// Both bounds' log2 come out of one map, so the log2 mirror renders
	// once.
	logs := pxCall(FnArrayMap,
		&Lambda{Params: []string{logArgParam}, Body: GoLog2Expr(pxBare(logArgParam))},
		pxCall(FnArray, lower, upper))
	logLower := func() Expr { return pxCall(FnArrayElement, pxBare(logsParam), pxInt(lowerAt)) }
	logUpper := pxCall(FnArrayElement, pxBare(logsParam), pxInt(upperAt))
	return BindExpr(logsParam, logs,
		GoExp2Expr(pxAdd(logLower(), pxMul(pxSub(logUpper, logLower()), fraction))))
}
