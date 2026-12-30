package chsql

import (
	"fmt"

	"github.com/tsouza/cerberus/internal/chplan"
)

// fnRender renders a chplan.Fn's full call expression — name, parens and
// args together — for a ClickHouse shape the plain `<name>(<args>)`
// writer in exprFunc / resolveAggFuncName cannot produce (a call whose
// argument list isn't a flat positional list, say). None of the Fn
// constants declared in internal/chplan/fn.go need one today — every
// current spelling is a plain CH identifier applied to positional args —
// so no entry below sets it. The hook exists so the first irregular
// shape #2060 PR 2-5 introduces has somewhere to go without another
// resolution-table redesign.
type fnRender func(b *Builder, args []chplan.Expr) error

// fnResolution is one chplan.Fn's ClickHouse rendering. Exactly one of Name
// (the common case) or Render (see fnRender) is set; nothing in this file
// sets both. AggFunc has no Render path — see resolveAggFuncName.
type fnResolution struct {
	Name   string
	Render fnRender
}

// fnResolutions is chsql's ClickHouse resolution table for chplan.Fn — the
// dialect-specific half of the vocabulary chplan/fn.go declares
// engine-agnostically. A future second dialect (ducksql, say) owns its
// own table of the same shape against the same chplan.Fn keys.
//
// Completeness in both directions — every declared Fn has an entry here,
// every entry here names a declared Fn — is enforced by
// fnresolution_completeness_test.go via a go/parser scan of fn.go's const
// block, not by hand-matching this table against that one.
var fnResolutions = map[chplan.Fn]fnResolution{
	// Array functions.
	chplan.FnArray:                  {Name: "array"},
	chplan.FnArrayAvg:               {Name: "arrayAvg"},
	chplan.FnArrayConcat:            {Name: "arrayConcat"},
	chplan.FnArrayCumSum:            {Name: "arrayCumSum"},
	chplan.FnArrayCumSumNonNegative: {Name: "arrayCumSumNonNegative"},
	chplan.FnArrayDifference:        {Name: "arrayDifference"},
	chplan.FnArrayDistinct:          {Name: "arrayDistinct"},
	chplan.FnArrayElement:           {Name: "arrayElement"},
	chplan.FnArrayEnumerate:         {Name: "arrayEnumerate"},
	chplan.FnArrayExists:            {Name: "arrayExists"},
	chplan.FnArrayFill:              {Name: "arrayFill"},
	chplan.FnArrayFilter:            {Name: "arrayFilter"},
	chplan.FnArrayFirstIndex:        {Name: "arrayFirstIndex"},
	chplan.FnArrayLastIndex:         {Name: "arrayLastIndex"},
	chplan.FnArrayFlatten:           {Name: "arrayFlatten"},
	chplan.FnArrayFold:              {Name: "arrayFold"},
	chplan.FnArrayJoin:              {Name: "arrayJoin"},
	chplan.FnArrayMap:               {Name: "arrayMap"},
	chplan.FnArrayMax:               {Name: "arrayMax"},
	chplan.FnArrayMin:               {Name: "arrayMin"},
	chplan.FnArrayPopBack:           {Name: "arrayPopBack"},
	chplan.FnArrayPopFront:          {Name: "arrayPopFront"},
	chplan.FnArrayPushFront:         {Name: "arrayPushFront"},
	chplan.FnArrayPushBack:          {Name: "arrayPushBack"},
	chplan.FnArrayReduce:            {Name: "arrayReduce"},
	chplan.FnArrayReduceInRanges:    {Name: "arrayReduceInRanges"},
	chplan.FnArrayResize:            {Name: "arrayResize"},
	chplan.FnArrayReverse:           {Name: "arrayReverse"},
	chplan.FnArraySlice:             {Name: "arraySlice"},
	chplan.FnArraySort:              {Name: "arraySort"},
	chplan.FnArraySplit:             {Name: "arraySplit"},
	chplan.FnArrayStringConcat:      {Name: "arrayStringConcat"},
	chplan.FnArraySum:               {Name: "arraySum"},
	chplan.FnArrayWithConstant:      {Name: "arrayWithConstant"},
	chplan.FnArrayZip:               {Name: "arrayZip"},
	chplan.FnEmptyArrayFloat64:      {Name: "emptyArrayFloat64"},
	chplan.FnArrayHas:               {Name: "has"},
	chplan.FnIndexOf:                {Name: "indexOf"},
	chplan.FnRange:                  {Name: "range"},
	chplan.FnTransform:              {Name: "transform"},
	chplan.FnTuple:                  {Name: "tuple"},
	chplan.FnTupleElement:           {Name: "tupleElement"},

	// Map functions.
	chplan.FnMap:      {Name: "map"},
	chplan.FnMapApply: {Name: "mapApply"},
	chplan.FnMapMerge: {Name: "mapConcat"},
	// FnMapContainsKey's Name entry below is only the fallback path a
	// non-JSON-strategy call takes: exprFunc special-cases this Fn ahead
	// of the resolveFn lookup (see exprMapContainsKey in builder.go) so
	// cerberus issue #2777's `has(JSONAllPaths(<col>), <key>)` JSON
	// rendering can call b.Expr on its args without creating a
	// package-init cycle through fnResolutions (a fnRender hook stored in
	// this map that itself calls b.Expr transitively reaches resolveFn,
	// which reads this very map — Go's initialization-dependency analysis
	// flags that as illegal even though it's runtime-safe). The Name
	// entry stays so resolveFn's completeness scan
	// (fnresolution_completeness_test.go) keeps validating this Fn is
	// declared exactly once, and so exprMapContainsKey's own fallback
	// renders the byte-identical `mapContains(...)` a plain Name
	// resolution always has.
	chplan.FnMapContainsKey: {Name: "mapContains"},
	// exprFunc renders FnMapKeysContain ahead of the resolveFn lookup
	// (exprMapKeysContain), for the same package-init reason as
	// FnMapContainsKey above. ClickHouse has no function of this name, so
	// the Name entry exists only for the completeness scan and is never
	// written into SQL.
	chplan.FnMapKeysContain: {Name: string(chplan.FnMapKeysContain)},
	// exprFunc renders FnPromPredictLinearGrid ahead of the resolveFn lookup
	// (promPredictLinearGridFrag), for the same package-init reason as
	// FnMapContainsKey above. ClickHouse has no function of this name, so
	// the Name entry exists only for the completeness scan and is never
	// written into SQL.
	chplan.FnPromPredictLinearGrid: {Name: string(chplan.FnPromPredictLinearGrid)},
	chplan.FnMapFilter:             {Name: "mapFilter"},
	chplan.FnMapFromArrays:         {Name: "mapFromArrays"},
	chplan.FnMapKeys:               {Name: "mapKeys"},
	chplan.FnMapSort:               {Name: chplan.CanonicalMapFunc},
	chplan.FnMapUpdate:             {Name: "mapUpdate"},
	chplan.FnMapValues:             {Name: "mapValues"},

	// String and regex functions.
	chplan.FnChar:                            {Name: "char"},
	chplan.FnCoalesce:                        {Name: "coalesce"},
	chplan.FnConcat:                          {Name: "concat"},
	chplan.FnCountSubstrings:                 {Name: "countSubstrings"},
	chplan.FnRegexExtractFirst:               {Name: "extract"},
	chplan.FnRegexExtractAll:                 {Name: "extractAll"},
	chplan.FnRegexExtractAllGroupsHorizontal: {Name: "extractAllGroupsHorizontal"},
	chplan.FnRegexExtractGroups:              {Name: "extractGroups"},
	chplan.FnExtractKeyValuePairs:            {Name: "extractKeyValuePairs"},
	chplan.FnIsValidJSON:                     {Name: "isValidJSON"},
	chplan.FnJSONExtract:                     {Name: "JSONExtract"},
	chplan.FnJSONExtractKeysAndValuesRaw:     {Name: "JSONExtractKeysAndValuesRaw"},
	chplan.FnJSONExtractString:               {Name: "JSONExtractString"},
	chplan.FnJSONHas:                         {Name: "JSONHas"},
	chplan.FnLeftPad:                         {Name: "leftPad"},
	chplan.FnLength:                          {Name: "length"},
	chplan.FnLower:                           {Name: "lower"},
	chplan.FnRegexMatch:                      {Name: "match"},
	chplan.FnNullIf:                          {Name: "nullIf"},
	chplan.FnParseTimeDelta:                  {Name: "parseTimeDelta"},
	chplan.FnStringPosition:                  {Name: "position"},
	chplan.FnReplaceAll:                      {Name: "replaceAll"},
	chplan.FnRegexReplaceAll:                 {Name: "replaceRegexpAll"},
	chplan.FnRegexReplaceFirst:               {Name: "replaceRegexpOne"},
	chplan.FnStartsWith:                      {Name: "startsWith"},
	chplan.FnSubstring:                       {Name: "substring"},
	chplan.FnBase64Encode:                    {Name: "base64Encode"},
	chplan.FnCountMatches:                    {Name: "countMatches"},
	chplan.FnEndsWith:                        {Name: "endsWith"},
	chplan.FnFormatDateTime:                  {Name: "formatDateTime"},
	chplan.FnLeftPadUTF8:                     {Name: "leftPadUTF8"},
	chplan.FnLengthUTF8:                      {Name: "lengthUTF8"},
	chplan.FnLowerUTF8:                       {Name: "lowerUTF8"},
	chplan.FnRepeat:                          {Name: "repeat"},
	chplan.FnReplaceOne:                      {Name: "replaceOne"},
	chplan.FnRightPadUTF8:                    {Name: "rightPadUTF8"},
	chplan.FnSubstringUTF8:                   {Name: "substringUTF8"},
	chplan.FnTrimBoth:                        {Name: "trimBoth"},
	chplan.FnTrimLeft:                        {Name: "trimLeft"},
	chplan.FnTrimRight:                       {Name: "trimRight"},
	chplan.FnUpperUTF8:                       {Name: "upperUTF8"},
	chplan.FnTryBase64Decode:                 {Name: "tryBase64Decode"},
	chplan.FnEncodeURLFormComponent:          {Name: "encodeURLFormComponent"},
	chplan.FnDecodeURLFormComponent:          {Name: "decodeURLFormComponent"},
	chplan.FnSplitByString:                   {Name: "splitByString"},
	chplan.FnReinterpretAsUInt8:              {Name: "reinterpretAsUInt8"},
	chplan.FnHex:                             {Name: "hex"},
	chplan.FnIsValidUTF8:                     {Name: "isValidUTF8"},
	chplan.FnTranslateUTF8:                   {Name: "translateUTF8"},
	chplan.FnToJSONString:                    {Name: "toJSONString"},
	chplan.FnToString:                        {Name: "toString"},
	chplan.FnToLowCardinality:                {Name: "toLowCardinality"},
	chplan.FnXxHash64:                        {Name: "xxHash64"},
	chplan.FnSipHash128:                      {Name: "sipHash128"},

	// Control-flow and null-handling functions.
	chplan.FnGreatest:   {Name: "greatest"},
	chplan.FnLeast:      {Name: "least"},
	chplan.FnIf:         {Name: "if"},
	chplan.FnIfNull:     {Name: "ifNull"},
	chplan.FnIndexHint:  {Name: "indexHint"},
	chplan.FnIdentity:   {Name: "identity"},
	chplan.FnIsInfinite: {Name: "isInfinite"},
	chplan.FnIsNaN:      {Name: "isNaN"},
	chplan.FnIsNotNull:  {Name: "isNotNull"},
	chplan.FnMultiIf:    {Name: "multiIf"},
	chplan.FnNot:        {Name: "not"},
	chplan.FnThrowIf:    {Name: "throwIf"},

	// timeSeries tag/group functions (chopt.FeatureTSGridTagGroups, cerberus
	// issue #2750; chopt.FeatureTSThrowDuplicateSeriesIf, cerberus issue
	// #3038) — see internal/chplan/fn.go's own doc for each.
	chplan.FnTimeSeriesTagsToGroup:            {Name: "timeSeriesTagsToGroup"},
	chplan.FnTimeSeriesGroupToTags:            {Name: "timeSeriesGroupToTags"},
	chplan.FnTimeSeriesThrowDuplicateSeriesIf: {Name: "timeSeriesThrowDuplicateSeriesIf"},

	// Type-cast and numeric-conversion functions.
	chplan.FnAccurateCastOrNull:        {Name: "accurateCastOrNull"},
	chplan.FnAssumeNotNull:             {Name: "assumeNotNull"},
	chplan.FnCast:                      {Name: "CAST"},
	chplan.FnParseDateTime64BestEffort: {Name: "parseDateTime64BestEffort"},
	chplan.FnReinterpretAsFloat64:      {Name: "reinterpretAsFloat64"},
	chplan.FnReinterpretAsUInt64:       {Name: "reinterpretAsUInt64"},
	chplan.FnToFloat64:                 {Name: "toFloat64"},
	chplan.FnToFloat64OrNull:           {Name: "toFloat64OrNull"},
	chplan.FnToFloat64OrZero:           {Name: "toFloat64OrZero"},
	chplan.FnToInt64:                   {Name: "toInt64"},
	chplan.FnToInt64OrNull:             {Name: "toInt64OrNull"},
	chplan.FnToInt64OrZero:             {Name: "toInt64OrZero"},
	chplan.FnToIntervalNanosecond:      {Name: "toIntervalNanosecond"},
	chplan.FnToNullable:                {Name: "toNullable"},
	chplan.FnToUInt8:                   {Name: "toUInt8"},
	chplan.FnToUInt32:                  {Name: "toUInt32"},
	chplan.FnToUInt64:                  {Name: "toUInt64"},
	chplan.FnToUInt64OrZero:            {Name: "toUInt64OrZero"},
	chplan.FnToIPv4:                    {Name: "toIPv4"},
	chplan.FnToIPv4OrNull:              {Name: "toIPv4OrNull"},
	chplan.FnToIPv6:                    {Name: "toIPv6"},
	chplan.FnToIPv6OrNull:              {Name: "toIPv6OrNull"},
	chplan.FnIsIPv6String:              {Name: "isIPv6String"},

	// Date and time functions.
	chplan.FnAddSeconds:      {Name: "addSeconds"},
	chplan.FnDateDiff:        {Name: "dateDiff"},
	chplan.FnFromUnixNanos:   {Name: "fromUnixTimestamp64Nano"},
	chplan.FnFromUnixMicros:  {Name: "fromUnixTimestamp64Micro"},
	chplan.FnFromUnixMillis:  {Name: "fromUnixTimestamp64Milli"},
	chplan.FnFromUnixSeconds: {Name: "fromUnixTimestamp"},
	chplan.FnNow:             {Name: "now"},
	chplan.FnNow64:           {Name: "now64"},
	chplan.FnToUnixMillis:    {Name: "toUnixTimestamp64Milli"},
	chplan.FnToUnixNanos:     {Name: "toUnixTimestamp64Nano"},

	// Math functions.
	chplan.FnBitAnd:        {Name: "bitAnd"},
	chplan.FnBitOr:         {Name: "bitOr"},
	chplan.FnAbs:           {Name: "abs"},
	chplan.FnBitShiftLeft:  {Name: "bitShiftLeft"},
	chplan.FnBitShiftRight: {Name: "bitShiftRight"},
	chplan.FnCeil:          {Name: "ceil"},
	chplan.FnExp:           {Name: "exp"},
	chplan.FnFloor:         {Name: "floor"},
	chplan.FnTrunc:         {Name: "trunc"},
	chplan.FnLn:            {Name: "log"},
	chplan.FnLog2:          {Name: "log2"},
	chplan.FnLog10:         {Name: "log10"},
	chplan.FnIntDiv:        {Name: "intDiv"},
	chplan.FnModulo:        {Name: "modulo"},
	chplan.FnPow:           {Name: "pow"},
	chplan.FnRound:         {Name: "round"},
	chplan.FnSign:          {Name: "sign"},
	chplan.FnSqrt:          {Name: "sqrt"},
	chplan.FnAcos:          {Name: "acos"},
	chplan.FnAcosh:         {Name: "acosh"},
	chplan.FnAsin:          {Name: "asin"},
	chplan.FnAsinh:         {Name: "asinh"},
	chplan.FnAtan:          {Name: "atan"},
	chplan.FnAtanh:         {Name: "atanh"},
	chplan.FnCos:           {Name: "cos"},
	chplan.FnCosh:          {Name: "cosh"},
	chplan.FnSin:           {Name: "sin"},
	chplan.FnSinh:          {Name: "sinh"},
	chplan.FnTan:           {Name: "tan"},
	chplan.FnTanh:          {Name: "tanh"},
	chplan.FnDegrees:       {Name: "degrees"},
	chplan.FnRadians:       {Name: "radians"},

	// Aggregate functions.
	chplan.FnAny:                 {Name: "any"},
	chplan.FnArgMax:              {Name: "argMax"},
	chplan.FnArgMin:              {Name: "argMin"},
	chplan.FnAvg:                 {Name: "avg"},
	chplan.FnCount:               {Name: "count"},
	chplan.FnCountEqual:          {Name: "countEqual"},
	chplan.FnGroupArray:          {Name: "groupArray"},
	chplan.FnGroupUniqArrayArray: {Name: "groupUniqArrayArray"},
	chplan.FnMax:                 {Name: "max"},
	chplan.FnMin:                 {Name: "min"},
	// The NaN-skipping pair resolves to the aggregate it restricts; an
	// AggFunc renders it as nanSkippingExtremeFrag (aggFuncFrag).
	chplan.FnMaxSkipNaN:     {Name: "max"},
	chplan.FnMinSkipNaN:     {Name: "min"},
	chplan.FnQuantile:       {Name: "quantileExactInclusive"},
	chplan.FnQuantiles:      {Name: "quantilesExactInclusive"},
	chplan.FnStddevPop:      {Name: "stddevPop"},
	chplan.FnSum:            {Name: "sum"},
	chplan.FnSumForEach:     {Name: "sumForEach"},
	chplan.FnSumMap:         {Name: "sumMap"},
	chplan.FnUniqCombined64: {Name: "uniqCombined64"},
	chplan.FnUniqExact:      {Name: "uniqExact"},
	chplan.FnUniqUpTo:       {Name: "uniqUpTo"},
	chplan.FnVarPop:         {Name: "varPop"},
}

// resolveFn resolves a sealed plan symbol to this emitter's ClickHouse
// rendering. An empty or undeclared Fn fails closed rather than emitting a raw
// or empty function identifier.
func resolveFn(fn chplan.Fn) (resolvedName string, render fnRender, err error) {
	resolution, ok := fnResolutions[fn]
	if !ok {
		return "", nil, fmt.Errorf("%w: chplan.Fn %q has no chsql resolution — "+
			"fnresolution_completeness_test.go should have caught this before it ever reached "+
			"the emitter", ErrUnsupported, fn)
	}
	return resolution.Name, resolution.Render, nil
}

// combinatorSuffixes is chsql's ClickHouse rendering for each
// chplan.AggCombinator — the suffix resolveAggFuncName concatenates onto
// the base Fn's resolved name, in AggFunc.Combinators order, to produce
// CH's combined spelling (`argMin` + CombIf's "If" = `argMinIf`).
// Completeness against chplan's declared AggCombinator set is enforced
// the same way fnResolutions is, by fnresolution_completeness_test.go.
var combinatorSuffixes = map[chplan.AggCombinator]string{
	chplan.CombIf:      "If",
	chplan.CombOrNull:  "OrNull",
	chplan.CombForEach: "ForEach",
}

// resolveAggFuncName resolves af's rendered ClickHouse aggregate-function
// name via resolveFn, plus any AggFunc.Combinators suffixes composed onto
// it (see combinatorSuffixes) — `Fn: FnArgMin, Combinators:
// []chplan.AggCombinator{chplan.CombIf}` resolves to `argMinIf`, the same
// CH spelling a single combined Fn symbol would have produced before the
// structural Combinators split (issue #2280). AggFunc rendering
// (aggFuncFrag) has no fnRender path — every aggregate shape today is the
// plain `<name><combinators>[(<params>)](<args>)` ParamAgg produces — so
// a Fn resolving to a Render hook is itself an error here, not a
// silently-ignored hook.
func resolveAggFuncName(af chplan.AggFunc) (string, error) {
	name, render, err := resolveFn(af.Fn)
	if err != nil {
		return "", err
	}
	if render != nil {
		return "", fmt.Errorf("%w: chplan.Fn %q resolves via a render hook, "+
			"which AggFunc rendering does not support", ErrUnsupported, af.Fn)
	}
	for _, c := range af.Combinators {
		suffix, ok := combinatorSuffixes[c]
		if !ok {
			return "", fmt.Errorf("%w: chplan.AggCombinator %q has no chsql resolution — "+
				"fnresolution_completeness_test.go should have caught this before it ever reached "+
				"the emitter", ErrUnsupported, c)
		}
		name += suffix
	}
	return name, nil
}

// arrayReduceParametricFrag renders ClickHouse's
// `arrayReduce('<fn>(<params…>)', <arr>)` — the way a PARAMETRIC aggregate
// (one carrying its own parameter list, like `quantileExactInclusive(phi)`)
// is applied to an array expression rather than to a column.
//
// The aggregate's ClickHouse NAME is resolved through fnResolutions, the one
// table that owns every plan symbol's ClickHouse spelling. Before this helper
// the two `quantileExactInclusive` call sites in range_window.go retyped that
// name and glued the parameter onto it with `+`, so the table's own entry and
// the emitted token were two unpinned copies of one name, and a ClickHouse
// function token was being assembled by string concatenation outside
// builder.go.
//
// The spec is composed as a typed Call Frag and rendered once, then quoted
// through InlineLit: arrayReduce takes the aggregate as a STRING argument, so
// at the outer call site the rendered text is data, not SQL structure. Every
// parameter must therefore render as an inline literal — a `?`-bound
// parameter inside the quoted spec would bind at the wrong nesting level, so
// one is rejected here rather than emitted.
func arrayReduceParametricFrag(fn chplan.Fn, params []Frag, arr Frag) (Frag, error) {
	name, render, err := resolveFn(fn)
	if err != nil {
		return nil, err
	}
	if render != nil {
		return nil, fmt.Errorf("%w: chplan.Fn %q resolves via a render hook, "+
			"which has no parametric-aggregate spelling", ErrUnsupported, fn)
	}
	spec, args := Render(Call(name, params...))
	if len(args) != 0 {
		return nil, fmt.Errorf("%w: the parametric-aggregate spec for chplan.Fn %q bound %d "+
			"positional argument(s); its parameters must render as inline literals", ErrUnsupported, fn, len(args))
	}
	return Call("arrayReduce", InlineLit(spec), arr), nil
}

// FnGoRunes's render reaches the whole expression emitter, which reads
// fnResolutions, so it is registered here rather than in the literal.
func init() {
	fnResolutions[chplan.FnGoRunes] = fnResolution{Render: renderGoRunes}
}

// renderGoRunes renders chplan.FnGoRunes: its argument with every byte
// Go's decoder reads as invalid replaced by U+FFFD (see [replacementRunes]).
func renderGoRunes(b *Builder, args []chplan.Expr) error {
	if len(args) != 1 {
		return fmt.Errorf("%w: goRunes takes 1 argument, got %d", ErrUnsupported, len(args))
	}
	replacementRunes(exprFrag(args[0]))(b)
	return b.err
}
