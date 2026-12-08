package promql

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/prometheus/prometheus/promql/parser"
)

// anchoredSafeFunctions and smoothedSafeFunctions are Prometheus's
// AnchoredSafeFunctions and SmoothedSafeFunctions: the range functions the
// engine evaluates over an `anchored` or `smoothed` range selector. Over any
// other function it fails the query with the error
// [rangeModifierFunctionError] spells.
var (
	anchoredSafeFunctions = map[string]struct{}{
		changesWindowFn: {}, deltaWindowFn: {}, increaseWindowFn: {}, rateWindowFn: {}, resetsWindowFn: {},
	}
	smoothedSafeFunctions = map[string]struct{}{
		deltaWindowFn: {}, increaseWindowFn: {}, rateWindowFn: {},
	}
)

// rangeModifierError returns the rejection of a range selector whose
// selector vs carries the `anchored` or `smoothed` modifier, call being the
// function it is an argument of (nil outside a call), or nil when vs carries
// neither. The lowering has no arm for either modifier: it reads a
// selector's range and lookback the way an unmodified selector reads them,
// so lowering such a query would answer it as though the modifier were
// absent.
//
// The rejection is the 422 errorType=execution Prometheus gives a query it
// cannot evaluate. Over a function outside the modifier's safe set it is
// Prometheus's own error, word for word; over a safe function or outside a
// function call it names cerberus as the side that cannot answer.
func rangeModifierError(vs *parser.VectorSelector, call *parser.Call) error {
	if !vs.Anchored && !vs.Smoothed {
		return nil
	}
	modifier, safe := "anchored", anchoredSafeFunctions
	if vs.Smoothed {
		modifier, safe = "smoothed", smoothedSafeFunctions
	}
	if call == nil {
		return fmt.Errorf("promql: cerberus cannot answer the %s modifier on a range selector outside a function call (%s)", modifier, vs)
	}
	if _, ok := safe[call.Func.Name]; !ok {
		return rangeModifierFunctionError(modifier, safe, call.Func.Name)
	}
	return fmt.Errorf("promql: cerberus cannot answer %s() over a range selector carrying the %s modifier (%s): the lowering reads the range the way it reads an unmodified one", call.Func.Name, modifier, vs)
}

// instantModifierError returns the rejection of the instant selector vs when
// it carries `smoothed`, which Prometheus answers by interpolating each
// sample at the evaluation time, or nil. `anchored` on an instant selector is
// admitted: Prometheus reads it only on a range selector, so `m anchored`
// answers exactly as `m` does.
func instantModifierError(vs *parser.VectorSelector) error {
	if !vs.Smoothed {
		return nil
	}
	return fmt.Errorf("promql: cerberus cannot answer the smoothed modifier on an instant selector (%s): Prometheus interpolates each sample at the evaluation time, and the lowering has no arm for that", vs)
}

// rangeModifierFunctionError is Prometheus's evaluation error for the
// modifier over a function outside its safe set.
func rangeModifierFunctionError(modifier string, safe map[string]struct{}, fn string) error {
	return verbatimErrorf("%s modifier can only be used with: %s - not with %s", modifier, strings.Join(slices.Sorted(maps.Keys(safe)), ", "), fn)
}
