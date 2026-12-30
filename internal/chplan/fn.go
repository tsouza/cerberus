package chplan

// Fn is a symbolic, head-agnostic function identifier used by FuncCall
// and AggFunc in place of a raw ClickHouse spelling. Each constant names
// what the function DOES, not what CH calls it — the const block below is
// the complete vocabulary chsql's per-dialect resolution table
// (internal/chsql/fnresolution.go) must cover, and it is derived from
// source (see internal/chplan/fn_completeness_test.go and
// internal/chsql/fnresolution_completeness_test.go) rather than restated by
// hand anywhere else.
//
// A doc comment on each constant states its contract as this codebase's
// call sites actually use it: argument shapes and null/error behavior,
// not the full ClickHouse manual entry. Where CH's own name is not
// self-describing (a combinator suffix, an unrelated spelling for a
// PromQL-side concept) the doc comment says so.
//
// The vocabulary is sealed: construction sites use these symbols exclusively,
// and the emitter fails closed if a symbol has no resolution.
type Fn string

const (
	// Array functions.
	// array(x, y, ...) — an Array literal built from its positional arguments; the
	// CH element type is the common supertype.
	FnArray Fn = "array"

	// arrayAvg(arr) — the average of a numeric array's elements.
	FnArrayAvg Fn = "arrayAvg"

	// arrayConcat(arr1, arr2, ...) — arrays joined end to end, all operands the
	// same element type.
	FnArrayConcat Fn = "arrayConcat"

	// arrayCumSum(arr) — the running sum of a numeric array, same length as the
	// input.
	FnArrayCumSum Fn = "arrayCumSum"

	// arrayCumSumNonNegative(arr) — the running sum of a numeric array, reset to
	// zero whenever it would go negative: out[i] = max(0, out[i-1] + arr[i]).
	// Same length as the input.
	FnArrayCumSumNonNegative Fn = "arrayCumSumNonNegative"

	// arrayDifference(arr) — the differences between adjacent elements,
	// out[1] = 0 and out[i] = arr[i] - arr[i-1]. Same length as the input.
	FnArrayDifference Fn = "arrayDifference"

	// arrayDistinct(arr) — arr with duplicate elements removed, order of first
	// occurrence preserved.
	FnArrayDistinct Fn = "arrayDistinct"

	// arrayElement(arr, i) — the 1-based element at index i; out-of-range returns
	// the element type's zero value, never an error.
	FnArrayElement Fn = "arrayElement"

	// arrayEnumerate(arr) — [1, 2, ..., length(arr)], the 1-based position array
	// for arr.
	FnArrayEnumerate Fn = "arrayEnumerate"

	// arrayExists(lambda, arr) — true if the lambda predicate holds for at least
	// one element.
	FnArrayExists Fn = "arrayExists"

	// arrayFill(lambda, arr, ...) — arr with every element the lambda answers 0
	// for replaced by the element before it, scanning left to right; the first
	// element is never replaced. Same length as arr.
	FnArrayFill Fn = "arrayFill"

	// arrayFilter(lambda, arr) — the subsequence of arr whose elements satisfy the
	// lambda predicate.
	FnArrayFilter Fn = "arrayFilter"

	// arrayFirstIndex(lambda, arr) — the 1-based index of the first element of
	// arr the lambda predicate holds for; 0 when it holds for none.
	FnArrayFirstIndex Fn = "arrayFirstIndex"

	// arrayLastIndex(lambda, arr) — the 1-based index of the last element of
	// arr the lambda predicate holds for; 0 when it holds for none.
	FnArrayLastIndex Fn = "arrayLastIndex"

	// arrayFlatten(arrOfArr) — a nested array flattened by one level.
	FnArrayFlatten Fn = "arrayFlatten"

	// arrayFold(lambda, arr, init) — a left fold over arr, threading the lambda's
	// 2-arg accumulator from init.
	FnArrayFold Fn = "arrayFold"

	// arrayJoin(arr) — explodes arr into one output row per element; changes row
	// cardinality, not just column shape.
	FnArrayJoin Fn = "arrayJoin"

	// arrayMap(lambda, arr, ...) — arr (or several zipped arrays) transformed
	// element-wise by the lambda, same length as the input(s).
	FnArrayMap Fn = "arrayMap"

	// arrayMax(arr) — the maximum element of a numeric array.
	FnArrayMax Fn = "arrayMax"

	// arrayMin(arr) — the minimum element of a numeric array.
	FnArrayMin Fn = "arrayMin"

	// arrayPopBack(arr) — arr with its last element removed; empty input yields
	// empty output.
	FnArrayPopBack Fn = "arrayPopBack"

	// arrayPopFront(arr) — arr with its first element removed; empty input yields
	// empty output.
	FnArrayPopFront Fn = "arrayPopFront"

	// arrayPushFront(arr, x) — arr with x prepended.
	FnArrayPushFront Fn = "arrayPushFront"

	// arrayPushBack(arr, x) — arr with x appended.
	FnArrayPushBack Fn = "arrayPushBack"

	// arrayReduce(aggNameString, arr, ...) — arr(s) folded through the CH
	// aggregate named by the first, string-literal argument; the aggregate name
	// itself is data CH interprets, not a chsql-resolved Fn.
	FnArrayReduce Fn = "arrayReduce"

	// arrayReduceInRanges(aggNameString, ranges, arr, ...) — one aggregate
	// result per (offset, length) range of arr, where ranges is an
	// Array(Tuple(UInt, UInt)) of 1-based offsets. It is arrayReduce applied
	// to a whole LIST of sub-arrays at once, which is what lets a caller
	// fold arr slice-by-slice without a lambda that CAPTURES arr — the
	// capture ClickHouse pays for by replicating the captured array once per
	// element of the enclosing loop. The aggregate name is data CH
	// interprets, exactly as for FnArrayReduce.
	FnArrayReduceInRanges Fn = "arrayReduceInRanges"

	// arrayResize(arr, size, extender) — arr truncated or padded with
	// `extender` to exactly `size` elements. It is how a caller pins an
	// array's LENGTH when the expression producing it derives that length
	// from its own input rather than from the caller's contract — most
	// visibly arrayReduce('sumForEach', …), whose result is as long as the
	// longest array it folded and therefore EMPTY when it folded none.
	FnArrayResize Fn = "arrayResize"

	// arrayReverse(arr) — arr with element order reversed.
	FnArrayReverse Fn = "arrayReverse"

	// arraySlice(arr, offset[, length]) — a 1-based sub-array; a negative offset
	// counts from the end, as in CH.
	FnArraySlice Fn = "arraySlice"

	// arraySort([lambda,] arr) — arr sorted ascending, optionally by a lambda-
	// derived sort key.
	FnArraySort Fn = "arraySort"

	// arraySplit(lambda, arr, ...) — arr cut into consecutive sub-arrays, a new
	// one starting at every element the lambda answers non-zero for (never
	// before the first element). An empty arr yields an empty array.
	FnArraySplit Fn = "arraySplit"

	// arrayStringConcat(arr[, sep]) — the elements of a string array joined with
	// sep (default '').
	FnArrayStringConcat Fn = "arrayStringConcat"

	// arraySum(arr) — the sum of a numeric array's elements.
	FnArraySum Fn = "arraySum"

	// arrayWithConstant(n, x) — an array of n copies of x.
	FnArrayWithConstant Fn = "arrayWithConstant"

	// arrayZip(arr1, arr2, ...) — same-length arrays zipped into an array of
	// tuples.
	FnArrayZip Fn = "arrayZip"

	// emptyArrayFloat64() — the nullary empty Array(Float64) literal.
	FnEmptyArrayFloat64 Fn = "emptyArrayFloat64"

	// has(arr, x) — true if x is an element of arr (equality, not
	// substring/regex).
	FnArrayHas Fn = "has"

	// indexOf(arr, x) — the 1-based position of the first element of arr equal
	// to x, or 0 when arr holds no such element.
	FnIndexOf Fn = "indexOf"

	// range([start,] end[, step]) — the half-open numeric sequence [start, end) as
	// an Array, default start 0 and step 1.
	FnRange Fn = "range"

	// transform(x, from, to[, default]) — x looked up in the parallel from/to
	// arrays and mapped to the matching to element, or default (or x itself with
	// the 3-arg form) if absent.
	FnTransform Fn = "transform"

	// tuple(x, y, ...) — a Tuple literal built from its positional arguments.
	FnTuple Fn = "tuple"

	// tupleElement(t, i) — the 1-based i-th element of tuple t.
	FnTupleElement Fn = "tupleElement"

	// Map functions.
	// map(k1, v1, k2, v2, ...) — a Map literal built from alternating key/value
	// arguments.
	FnMap Fn = "map"

	// mapApply(lambda, m) — m with the lambda applied to each (key, value) pair,
	// producing a new map of the lambda's (key, value) results.
	FnMapApply Fn = "mapApply"

	// mapConcat(m1, m2, ...) — the operands' entries concatenated left to
	// right. A key present in more than one operand is NOT collapsed: the
	// result holds every copy, a subscript read returns the FIRST one, and
	// the map compares and groups by all of them. An overlay that must
	// replace a key strips it from the earlier operands first.
	FnMapMerge Fn = "mapConcat"

	// mapContains(m, k) — true if k is a key of m.
	FnMapContainsKey Fn = "mapContains"

	// mapKeysContain(m, k) — mapContains(m, k) read from the keys
	// subcolumn of m, a bare map column: `has(m.keys, k)`. In the SELECT
	// that reads the table, ClickHouse reads the keys alone where
	// mapContains reads the whole map. ClickHouse has no function of this
	// name; chsql renders it, and renders any other first argument as
	// mapContains.
	FnMapKeysContain Fn = "mapKeysContain"

	// mapFilter(lambda, m) — the sub-map of m whose (key, value) pairs satisfy the
	// 2-arg lambda predicate.
	FnMapFilter Fn = "mapFilter"

	// mapFromArrays(keys, values) — a Map built by pairing the same-length keys
	// and values arrays positionally.
	FnMapFromArrays Fn = "mapFromArrays"

	// mapKeys(m) — m's keys as an Array, in map iteration order.
	FnMapKeys Fn = "mapKeys"

	// mapSort(m) — m with its entries in a canonical key order; establishes the
	// series-identity key-order invariant (see CanonicalMapFunc), whose
	// spelling this constant reuses rather than restates.
	FnMapSort Fn = CanonicalMapFunc

	// mapUpdate(m1, m2) — m1 with every key of m2 overwritten (or inserted) from
	// m2; keys unique to m1 are kept.
	FnMapUpdate Fn = "mapUpdate"

	// mapValues(m) — m's values as an Array, in map iteration order (parallel to
	// mapKeys).
	FnMapValues Fn = "mapValues"

	// String and regex functions.
	// char(code1, code2, ...) — a String built by treating each integer argument
	// as one character code.
	FnChar Fn = "char"

	// coalesce(x, y, ...) — the first non-NULL argument, left to right; NULL if
	// every argument is NULL.
	FnCoalesce Fn = "coalesce"

	// concat(x, y, ...) — string arguments concatenated; non-string operands are
	// not implicitly stringified by this Fn.
	FnConcat Fn = "concat"

	// countSubstrings(haystack, needle) — the number of non-overlapping
	// occurrences of needle in haystack.
	FnCountSubstrings Fn = "countSubstrings"

	// extract(haystack, pattern) — the first regex match, or the first capture
	// group when the pattern has one; '' if no match.
	FnRegexExtractFirst Fn = "extract"

	// extractAll(haystack, pattern) — every regex match (or first-group capture)
	// as Array(String); empty array if no match.
	FnRegexExtractAll Fn = "extractAll"

	// extractAllGroupsHorizontal(haystack, pattern) — every match's capture groups
	// as Array(Array(String)), outer array indexed by match, inner by group.
	FnRegexExtractAllGroupsHorizontal Fn = "extractAllGroupsHorizontal"

	// extractGroups(haystack, pattern) — the capture groups of the leftmost-first
	// match as Array(String), as Go's FindStringSubmatch reports them: '' for a
	// group that did not participate, and an empty array if there is no match.
	FnRegexExtractGroups Fn = "extractGroups"

	// extractKeyValuePairs(s) — s's `key=value`-shaped substrings parsed into
	// Map(String, String).
	FnExtractKeyValuePairs Fn = "extractKeyValuePairs"

	// isValidJSON(s) — true if s parses as well-formed JSON.
	FnIsValidJSON Fn = "isValidJSON"

	// JSONExtractKeysAndValuesRaw(json) — key/raw-JSON-value pairs of a JSON
	// object as Array(Tuple(String, String)).
	FnJSONExtractKeysAndValuesRaw Fn = "JSONExtractKeysAndValuesRaw"

	// JSONExtract(json, returnType[, path...]) — a JSON value decoded as the
	// supplied ClickHouse type. Used by generic expression-shape tests and kept
	// symbolic so even uncommon typed calls cannot bypass the vocabulary.
	FnJSONExtract Fn = "JSONExtract"

	// JSONExtractString(json, path...) — a JSON string field, unescaped; returns
	// '' if the path is absent or not a string.
	FnJSONExtractString Fn = "JSONExtractString"
	// FnJSONHas reports whether a JSON document has a value at a path.
	FnJSONHas Fn = "JSONHas"

	// leftPad(s, len[, pad]) — s left-padded to len characters with pad (default
	// space); truncated, not padded, if already longer.
	FnLeftPad Fn = "leftPad"

	// length(x) — the element count of an Array/Map, or the byte length of a
	// String.
	FnLength Fn = "length"

	// lower(s) — s with ASCII letters lowercased.
	FnLower Fn = "lower"

	// match(haystack, pattern) — true if pattern (an re2 regular expression)
	// matches anywhere in haystack.
	FnRegexMatch Fn = "match"

	// nullIf(x, y) — NULL when x equals y, else x.
	FnNullIf Fn = "nullIf"

	// parseTimeDelta(s) — a human-readable duration string parsed to a Float64
	// second count.
	FnParseTimeDelta Fn = "parseTimeDelta"

	// position(haystack, needle[, startPos]) — the 1-based first occurrence of
	// needle in haystack, or 0 if absent.
	FnStringPosition Fn = "position"

	// replaceAll(haystack, pattern, replacement) — every literal (non-regex)
	// occurrence of pattern replaced.
	FnReplaceAll Fn = "replaceAll"

	// replaceRegexpAll(haystack, pattern, replacement) — every regex match of
	// pattern replaced; replacement may reference capture groups (\1, ...).
	FnRegexReplaceAll Fn = "replaceRegexpAll"

	// replaceRegexpOne(haystack, pattern, replacement) — only the first regex
	// match of pattern replaced.
	FnRegexReplaceFirst Fn = "replaceRegexpOne"

	// startsWith(s, prefix) — true if s begins with prefix.
	FnStartsWith Fn = "startsWith"

	// substring(s, offset[, length]) — a 1-based substring; a negative offset
	// counts from the end, as in CH.
	FnSubstring Fn = "substring"

	// base64Encode(s) — s in standard base64 with padding.
	FnBase64Encode Fn = "base64Encode"

	// countMatches(haystack, pattern) — the number of non-overlapping regex
	// matches of pattern in haystack, as UInt64.
	FnCountMatches Fn = "countMatches"

	// endsWith(s, suffix) — true if s ends with suffix.
	FnEndsWith Fn = "endsWith"

	// formatDateTime(t, format, timezone) — t rendered with a MySQL-style
	// format string in the named zone.
	FnFormatDateTime Fn = "formatDateTime"

	// leftPadUTF8(s, len, pad) — s left-padded with pad to len code points;
	// cut to its first len code points if longer.
	FnLeftPadUTF8 Fn = "leftPadUTF8"

	// lengthUTF8(s) — the number of code points in a UTF-8 String.
	FnLengthUTF8 Fn = "lengthUTF8"

	// goRunes(s) — s as Go's UTF-8 decoder reads it: every byte that does not
	// begin a valid UTF-8 sequence replaced by U+FFFD, one per byte. Rendered
	// by chsql (see its fnRender hook), not by a ClickHouse function of that
	// name.
	FnGoRunes Fn = "goRunes"

	// isValidUTF8(s) — true if s is valid UTF-8, by the rules of Go's
	// utf8.ValidString.
	FnIsValidUTF8 Fn = "isValidUTF8"

	// lowerUTF8(s) — s with every code point lowercased.
	FnLowerUTF8 Fn = "lowerUTF8"

	// repeat(s, n) — s concatenated n times.
	FnRepeat Fn = "repeat"

	// replaceOne(haystack, pattern, replacement) — the first literal
	// (non-regex) occurrence of pattern replaced.
	FnReplaceOne Fn = "replaceOne"

	// rightPadUTF8(s, len, pad) — s right-padded with pad to len code points;
	// cut to its first len code points if longer.
	FnRightPadUTF8 Fn = "rightPadUTF8"

	// substringUTF8(s, offset[, length]) — substring over code points; a
	// negative offset counts from the end.
	FnSubstringUTF8 Fn = "substringUTF8"

	// translateUTF8(s, from, to) — s with each code point of from replaced by
	// the code point at the same position of to; from and to have equal code
	// point counts.
	FnTranslateUTF8 Fn = "translateUTF8"

	// trimBoth(s, chars) — s with every leading and trailing byte in chars
	// removed.
	FnTrimBoth Fn = "trimBoth"

	// trimLeft(s, chars) — s with every leading byte in chars removed.
	FnTrimLeft Fn = "trimLeft"

	// trimRight(s, chars) — s with every trailing byte in chars removed.
	FnTrimRight Fn = "trimRight"

	// upperUTF8(s) — s with every code point uppercased.
	FnUpperUTF8 Fn = "upperUTF8"

	// tryBase64Decode(s) — the bytes the standard, padded base64 text s
	// encodes; the empty string when s is not valid base64.
	FnTryBase64Decode Fn = "tryBase64Decode"

	// encodeURLFormComponent(s) — s percent-encoded as a form value: every
	// byte but `A-Za-z0-9-_.~` as `%HH` in upper-case hex, a space as `+`.
	FnEncodeURLFormComponent Fn = "encodeURLFormComponent"

	// decodeURLFormComponent(s) — s with every `%HH` escape decoded to its
	// byte and every `+` read as a space.
	FnDecodeURLFormComponent Fn = "decodeURLFormComponent"

	// splitByString(sep, s) — s split at every occurrence of sep; an empty
	// sep splits s into its single bytes.
	FnSplitByString Fn = "splitByString"

	// reinterpretAsUInt8(s) — the first byte of s as a UInt8.
	FnReinterpretAsUInt8 Fn = "reinterpretAsUInt8"

	// hex(x) — x in upper-case hexadecimal: two digits per byte of a String,
	// the minimal even number of digits for an unsigned integer.
	FnHex Fn = "hex"

	// toJSONString(x) — x serialised to a JSON-text String.
	FnToJSONString Fn = "toJSONString"

	// toString(x) — x's default textual representation as a String.
	FnToString Fn = "toString"

	// toLowCardinality(x) — x as LowCardinality(String): a dictionary of
	// its distinct values per block, over which ClickHouse evaluates a
	// function of x once per distinct value.
	FnToLowCardinality Fn = "toLowCardinality"

	// xxHash64(x) — the 64-bit xxHash of x's byte representation, as UInt64.
	FnXxHash64 Fn = "xxHash64"

	// sipHash128(x) — the 128-bit SipHash of x, as FixedString(16).
	FnSipHash128 Fn = "sipHash128"

	// Control-flow and null-handling functions.
	// greatest(x, y, ...) — the maximum of its arguments; NULL propagates only per
	// CH's usual comparison rules, not specially.
	FnGreatest Fn = "greatest"

	// least(x, y, ...) — the minimum of its arguments.
	FnLeast Fn = "least"

	// if(cond, then, else) — then when cond is true, else otherwise; then and else
	// must share a common type.
	FnIf Fn = "if"

	// ifNull(x, default) — x, or default when x is NULL.
	FnIfNull Fn = "ifNull"

	// indexHint(cond) — always true. ClickHouse reads cond only to choose the
	// partitions, parts and granules to read, so rows cond rejects stay.
	FnIndexHint Fn = "indexHint"

	// identity(x) — x. ClickHouse chooses the partitions, parts and granules
	// to read without looking inside it.
	FnIdentity Fn = "identity"

	// isInfinite(x) — true if the Float64 x is +Inf or -Inf.
	FnIsInfinite Fn = "isInfinite"

	// isNaN(x) — true if the Float64 x is NaN.
	FnIsNaN Fn = "isNaN"

	// isNotNull(x) — true unless x is NULL.
	FnIsNotNull Fn = "isNotNull"

	// multiIf(cond1, then1, cond2, then2, ..., else) — the first then whose cond
	// is true, else if none match; all then/else branches share a common type.
	FnMultiIf Fn = "multiIf"

	// not(x) — the boolean negation of x.
	FnNot Fn = "not"

	// throwIf(cond[, message]) — aborts the query with message when cond is true;
	// evaluates to 0 otherwise, so it composes as an expression.
	FnThrowIf Fn = "throwIf"

	// timeSeriesTagsToGroup(tags) — a deterministic-in-scope-of-query UInt64
	// surrogate for the Map(String,String) tags value: every call with an
	// equal tag SET (order-independent — verified against a real ClickHouse
	// 26.1 server) returns the same id within one query execution, and a
	// different set returns a different id. The id has NO meaning outside the
	// query that produced it (chopt.FeatureTSGridTagGroups's own doc explains
	// why), so it may only be compared / grouped / joined on within a single
	// statement, never persisted or compared across statements.
	FnTimeSeriesTagsToGroup Fn = "timeSeriesTagsToGroup"

	// timeSeriesGroupToTags(group) — the Array(Tuple(String,String)) inverse
	// of [FnTimeSeriesTagsToGroup] within the SAME query: it can only resolve
	// a group id produced earlier in the identical statement. Cast to
	// Map(String,String) to match the schema's Attributes column type
	// (verified against a real ClickHouse 26.1 server — the cast is lossless
	// and order-independent).
	FnTimeSeriesGroupToTags Fn = "timeSeriesGroupToTags"

	// timeSeriesThrowDuplicateSeriesIf(condition, group) — throwIf's
	// collector-backed sibling for the duplicate-labelset guard (cerberus
	// issue #3038): when condition (a UInt8, typically `count() > 1`) is
	// true it aborts the query with `Multiple series have the same tags
	// <tags>, duplicate series in the same result set are not allowed`,
	// naming the ACTUAL colliding tags rather than a static message; it
	// evaluates to 0 otherwise, so it composes as an expression exactly like
	// [FnThrowIf]. `group` must be a UInt64 [FnTimeSeriesTagsToGroup] id
	// (verified directly against a real ClickHouse 26.2+ server — passing
	// anything else, including the raw Attributes Map, is rejected with
	// ILLEGAL_TYPE_OF_ARGUMENT); the id is resolved back to its source tags
	// via the same per-query ContextTimeSeriesTagsCollector
	// [FnTimeSeriesGroupToTags] reads (chopt.FeatureTSGridTagGroups's own
	// doc), so the group id need not have been produced by a GROUP BY key —
	// a fresh timeSeriesTagsToGroup(Attributes) call reads the same
	// collector. Present only on ClickHouse >= 26.2 (chopt.
	// FeatureTSThrowDuplicateSeriesIf's own doc has the version-floor
	// verification).
	FnTimeSeriesThrowDuplicateSeriesIf Fn = "timeSeriesThrowDuplicateSeriesIf"

	// Type-cast and numeric-conversion functions.
	// accurateCastOrNull(x, 'T') — x converted to the type T, NULL where T
	// cannot hold x: a float outside T's range, infinite or NaN.
	FnAccurateCastOrNull Fn = "accurateCastOrNull"

	// assumeNotNull(x) — x's Nullable wrapper dropped without a runtime check; a
	// NULL operand renders as the underlying type's default, not an error.
	FnAssumeNotNull Fn = "assumeNotNull"

	// CAST(<expr> AS <type>) — the second argument renders as a bare type token,
	// not a bound value.
	FnCast Fn = "CAST"

	// parseDateTime64BestEffort(s, precision) — the string s parsed as a
	// DateTime64 at the given fractional-second precision, honouring any
	// timezone designator s carries. TimeLiteral builds every absolute time
	// literal with it.
	FnParseDateTime64BestEffort Fn = "parseDateTime64BestEffort"

	// reinterpretAsFloat64(x) — the Float64 whose IEEE-754 bit pattern is the
	// integer x's bytes: a bit-exact reinterpretation, not a numeric cast, so a
	// NaN payload survives it.
	FnReinterpretAsFloat64 Fn = "reinterpretAsFloat64"

	// reinterpretAsUInt64(x) — the UInt64 whose bytes are x's: a bit-exact
	// reinterpretation, not a numeric cast. For a Float64 x it is the IEEE-754
	// bit pattern, so two NaNs with different payloads compare unequal; for an
	// Int64 x it is the two's-complement bit pattern, Go's uint64(x).
	FnReinterpretAsUInt64 Fn = "reinterpretAsUInt64"

	// toFloat64(x) — x cast to Float64; aborts the query if x cannot be
	// represented (use ToFloat64OrNull/ToFloat64OrZero to avoid that).
	FnToFloat64 Fn = "toFloat64"

	// toFloat64OrNull(x) — x cast to Nullable(Float64), or NULL if x cannot be
	// parsed/represented.
	FnToFloat64OrNull Fn = "toFloat64OrNull"

	// toFloat64OrZero(x) — x cast to Float64, or 0 if x cannot be
	// parsed/represented.
	FnToFloat64OrZero Fn = "toFloat64OrZero"

	// toInt64(x) — x cast to Int64; aborts the query if x cannot be represented.
	FnToInt64 Fn = "toInt64"

	// toInt64OrZero(x) — x cast to Int64, or 0 if x cannot be parsed/
	// represented. Use over the throwing FnToInt64 whenever the caller's
	// own conditional guards the value against ever reading a genuinely
	// unparseable string — a `multiIf`/`if` branch ClickHouse's vectorized
	// evaluator may still evaluate even when its condition selects the
	// OTHER branch (see nativeHistogramShortestGString's own doc for a
	// worked case).
	FnToInt64OrZero Fn = "toInt64OrZero"

	// toInt64OrNull(s) — the String s parsed as an Int64, or NULL when s is
	// not an integer's decimal text ("5.0", "", "abc" are NULL).
	FnToInt64OrNull Fn = "toInt64OrNull"

	// toIntervalNanosecond(n) — the Interval value of n nanoseconds, usable in
	// DateTime64 arithmetic.
	FnToIntervalNanosecond Fn = "toIntervalNanosecond"

	// toNullable(x) — x's type wrapped as Nullable, value unchanged.
	FnToNullable Fn = "toNullable"

	// toUInt8(x) — x cast to UInt8; for an integer in [0, 255], x itself.
	FnToUInt8 Fn = "toUInt8"

	// toUInt32(x) — x cast to UInt32; aborts the query if x is negative or out of
	// range.
	FnToUInt32 Fn = "toUInt32"

	// toUInt64(x) — x cast to UInt64; aborts the query if x is negative or out of
	// range.
	FnToUInt64 Fn = "toUInt64"

	// toUInt64OrZero(s) — the String s parsed as a UInt64, or 0 when s is empty
	// or not an unsigned integer. Never throws.
	FnToUInt64OrZero Fn = "toUInt64OrZero"

	// toIPv4(s) — s (dotted-quad string) cast to IPv4; aborts the query if s does
	// not parse.
	FnToIPv4 Fn = "toIPv4"

	// toIPv4OrNull(s) — s cast to Nullable(IPv4), or NULL if s does not parse.
	FnToIPv4OrNull Fn = "toIPv4OrNull"

	// toIPv6(s) — s cast to IPv6; aborts the query if s does not parse.
	FnToIPv6 Fn = "toIPv6"

	// toIPv6OrNull(s) — s cast to Nullable(IPv6), or NULL if s does not parse.
	FnToIPv6OrNull Fn = "toIPv6OrNull"

	// isIPv6String(s) — true if s parses as a valid IPv6 address string.
	FnIsIPv6String Fn = "isIPv6String"

	// Date and time functions.
	// addSeconds(datetime, n) — datetime shifted forward by n seconds (n may be
	// negative).
	FnAddSeconds Fn = "addSeconds"

	// dateDiff(unit, start, end) — end - start expressed as a whole count of unit
	// (a string literal: 'second', 'day', ...).
	FnDateDiff Fn = "dateDiff"

	// fromUnixTimestamp64Nano(n) — the DateTime64(9) instant n nanoseconds after
	// the Unix epoch.
	FnFromUnixNanos Fn = "fromUnixTimestamp64Nano"

	// fromUnixTimestamp64Micro(n) — the DateTime64(6) instant n microseconds
	// after the Unix epoch.
	FnFromUnixMicros Fn = "fromUnixTimestamp64Micro"

	// fromUnixTimestamp64Milli(n) — the DateTime64(3) instant n milliseconds
	// after the Unix epoch.
	FnFromUnixMillis Fn = "fromUnixTimestamp64Milli"

	// fromUnixTimestamp(n) — the whole-second DateTime instant n seconds after
	// the Unix epoch.
	FnFromUnixSeconds Fn = "fromUnixTimestamp"

	// now() — the current instant as DateTime (second resolution).
	FnNow Fn = "now"

	// now64([precision]) — the current instant as DateTime64, at sub-second
	// precision.
	FnNow64 Fn = "now64"

	// toUnixTimestamp64Milli(dt) — dt (DateTime64) as an Int64 count of
	// milliseconds since the Unix epoch, TRUNCATING any sub-millisecond
	// tail. Used wherever a DateTime64(9) column must be compared against
	// Prometheus's own millisecond-resolution Point.T rather than leaking
	// nanosecond precision Prom never has.
	FnToUnixMillis Fn = "toUnixTimestamp64Milli"

	// toUnixTimestamp64Nano(dt) — dt (DateTime64) as an Int64 count of nanoseconds
	// since the Unix epoch.
	FnToUnixNanos Fn = "toUnixTimestamp64Nano"

	// Math functions.
	// bitAnd(x, y) — the bitwise AND of two integers.
	FnBitAnd Fn = "bitAnd"

	// bitOr(a, b) — the bitwise OR of two integers.
	FnBitOr Fn = "bitOr"

	// abs(x) — the absolute value of a numeric x.
	FnAbs Fn = "abs"

	// bitShiftLeft(x, n) — x left-shifted by n bits (integer operand).
	FnBitShiftLeft Fn = "bitShiftLeft"

	// bitShiftRight(x, n) — x right-shifted by n bits (integer operand).
	FnBitShiftRight Fn = "bitShiftRight"

	// ceil(x[, n]) — x rounded up to n decimal places (default 0).
	FnCeil Fn = "ceil"

	// exp(x) — e raised to the power x.
	FnExp Fn = "exp"

	// floor(x[, n]) — x rounded down to n decimal places (default 0).
	FnFloor Fn = "floor"

	// trunc(x) — x with its fractional part dropped, rounding toward zero.
	FnTrunc Fn = "trunc"

	// log(x) — the natural logarithm of x (CH's spelling for PromQL's ln).
	FnLn Fn = "log"

	// log2(x) — the base-2 logarithm of x.
	FnLog2 Fn = "log2"

	// log10(x) — the base-10 logarithm of x.
	FnLog10 Fn = "log10"

	// intDiv(a, b) — the integer quotient of a by b, rounded toward zero;
	// both operands integers. Throws on b = 0.
	FnIntDiv Fn = "intDiv"

	// modulo(a, b) — the integer remainder of a by b, taking a's sign
	// (truncated division, the partner of [FnIntDiv]); both operands
	// integers. Throws on b = 0. Not PromQL's `%`, which [OpMod] renders
	// with Go's float math.Mod semantics.
	FnModulo Fn = "modulo"

	// pow(base, exp) — base raised to the power exp.
	FnPow Fn = "pow"

	// round(x[, n]) — x rounded to n decimal places (default 0), half-away-from-
	// zero.
	FnRound Fn = "round"

	// sign(x) — -1, 0, or 1 according to the sign of numeric x.
	FnSign Fn = "sign"

	// sqrt(x) — the square root of a non-negative numeric x.
	FnSqrt Fn = "sqrt"

	// acos(x) — the arccosine of x (radians), x in [-1, 1].
	FnAcos Fn = "acos"

	// acosh(x) — the inverse hyperbolic cosine of x, x >= 1.
	FnAcosh Fn = "acosh"

	// asin(x) — the arcsine of x (radians), x in [-1, 1].
	FnAsin Fn = "asin"

	// asinh(x) — the inverse hyperbolic sine of x.
	FnAsinh Fn = "asinh"

	// atan(x) — the arctangent of x (radians).
	FnAtan Fn = "atan"

	// atanh(x) — the inverse hyperbolic tangent of x, x in (-1, 1).
	FnAtanh Fn = "atanh"

	// cos(x) — the cosine of x (radians).
	FnCos Fn = "cos"

	// cosh(x) — the hyperbolic cosine of x.
	FnCosh Fn = "cosh"

	// sin(x) — the sine of x (radians).
	FnSin Fn = "sin"

	// sinh(x) — the hyperbolic sine of x.
	FnSinh Fn = "sinh"

	// tan(x) — the tangent of x (radians).
	FnTan Fn = "tan"

	// tanh(x) — the hyperbolic tangent of x.
	FnTanh Fn = "tanh"

	// degrees(x) — x (radians) converted to degrees.
	FnDegrees Fn = "degrees"

	// radians(x) — x (degrees) converted to radians.
	FnRadians Fn = "radians"

	// promPredictLinearGrid(pairs, t, start, end, step) — Prometheus's
	// predict_linear over one window at every instant of a step grid: an
	// Array(Tuple(DateTime64(9), Float64)) holding, for each grid instant in
	// time order, that instant and the least-squares fit of pairs (an
	// Array(Tuple(DateTime64, Float64)) of samples in time order) with it as
	// the intercept time, read t (Float64) seconds past it; NaN for a window
	// of fewer than two samples. start, end and step are Int64 literals of
	// Unix nanoseconds, nanoseconds and nanoseconds, spelling the grid a
	// StepGrid of the same bounds emits. ClickHouse has no such function:
	// chsql renders it from Prometheus's own floating-point operations, as it
	// renders a predict_linear RangeWindow's value.
	FnPromPredictLinearGrid Fn = "promPredictLinearGrid"

	// Aggregate functions.
	// any(x) aggregate — an arbitrary (implementation-chosen, order-dependent)
	// non-NULL x from the group.
	FnAny Fn = "any"

	// argMax(arg, val) aggregate — the arg value from the row where val is maximal
	// in the group.
	FnArgMax Fn = "argMax"

	// argMin(arg, val) aggregate — the arg value from the row where val is minimal
	// in the group. Composed with AggFunc.Combinators' CombIf ("argMin over only
	// the rows where cond is true") to render CH's argMinIf.
	FnArgMin Fn = "argMin"

	// avg(x) aggregate — the arithmetic mean of non-NULL x in the group.
	FnAvg Fn = "avg"

	// count([x]) aggregate — row count, or non-NULL count of x when given an
	// argument.
	FnCount Fn = "count"

	// countEqual(arr, x) — the number of elements of arr equal to x.
	FnCountEqual Fn = "countEqual"

	// groupArray(x) aggregate — every x value in the group collected into an
	// Array, in an unspecified (block) order. Composed with AggFunc.Combinators'
	// CombIf ("groupArray over only the rows where cond is true") to render
	// CH's groupArrayIf.
	FnGroupArray Fn = "groupArray"

	// groupUniqArrayArray(arr) aggregate — the distinct elements of every
	// arr in the group, flattened into one Array in an unspecified order.
	FnGroupUniqArrayArray Fn = "groupUniqArrayArray"

	// max(x) aggregate — the maximum non-NULL x in the group.
	FnMax Fn = "max"

	// min(x) aggregate — the minimum non-NULL x in the group.
	FnMin Fn = "min"

	// maxSkipNaN(x) aggregate — the greatest x in the group that is not NaN,
	// or NaN when every x is NaN: PromQL's max and max_over_time, in which a
	// NaN sample loses to every other sample. internal/chsql renders it
	// without relying on how the server's own max orders a NaN.
	FnMaxSkipNaN Fn = "maxSkipNaN"

	// minSkipNaN(x) aggregate — the least x in the group that is not NaN, or
	// NaN when every x is NaN: PromQL's min and min_over_time. See
	// FnMaxSkipNaN.
	FnMinSkipNaN Fn = "minSkipNaN"

	// quantileExactInclusive(phi)(x) aggregate — the phi-th (0..1) percentile
	// of x in the group, computed exactly with inclusive linear interpolation
	// (the estimator Prometheus's own quantile() uses), not CH's reservoir
	// `quantile` estimate — internal/chsql/fnresolution.go maps it.
	FnQuantile Fn = "quantile"

	// quantilesExactInclusive(phi1, phi2, ...)(x) aggregate — every requested
	// percentile of x in the group as an Array(Float64), in parameter order,
	// with the same exact-inclusive estimator as FnQuantile.
	FnQuantiles Fn = "quantiles"

	// stddevPop(x) aggregate — the population standard deviation of x in the
	// group.
	FnStddevPop Fn = "stddevPop"

	// sum(x) aggregate — the sum of non-NULL x in the group.
	FnSum Fn = "sum"

	// sumForEach(array) aggregate — the positional sum of equally shaped arrays.
	FnSumForEach Fn = "sumForEach"

	// sumMap(keys, values) aggregate — keys/values summed key-wise across the
	// group into a Tuple(Array(K) sorted ascending, Array(V)); a key whose
	// summed value is exactly zero is DROPPED from the result (a real, load-
	// bearing ClickHouse quirk — see classicBucketSumMapMergeShaping's doc).
	FnSumMap Fn = "sumMap"

	// uniqExact(x) aggregate — the exact count of distinct x values in the group
	// (no sketch approximation).
	FnUniqExact Fn = "uniqExact"

	// uniqUpTo(N)(x) aggregate — the exact count of distinct x values in the
	// group, up to N; returns N+1 once the group holds more than N distinct
	// values rather than continuing to count exactly. N is a compile-time
	// parameter capped at 100 by ClickHouse itself (issue #2788: a K above 100
	// throws, not saturates) — cerberus's own cardinality pre-probe is the only
	// caller and always parameterises with exactly 100, so a probed group's
	// distinct-value count above that many is reported as "101", a deliberate,
	// documented saturation rather than an exact count past the cap.
	FnUniqUpTo Fn = "uniqUpTo"

	// uniqCombined64(x) aggregate — an APPROXIMATE, uncapped distinct-value
	// count over x (ClickHouse's HyperLogLog-family sketch, 64-bit hashing).
	// Unlike uniqUpTo(N) it never saturates: it keeps answering arbitrarily
	// far past any fixed cap, at the cost of being an estimate rather than an
	// exact count. cerberus's cardinality pre-probe (issue #2840) runs this
	// ALONGSIDE uniqUpTo(100), never in place of it — uniqUpTo stays the exact
	// answer below its cap, this is only consulted once that cap saturates and
	// the caller needs to know how far past it the true count lies.
	FnUniqCombined64 Fn = "uniqCombined64"

	// varPop(x) aggregate — the population variance of x in the group.
	FnVarPop Fn = "varPop"
)
