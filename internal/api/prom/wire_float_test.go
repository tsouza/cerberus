package prom

import (
	"math"
	"strconv"
	"testing"

	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// TestFormatWireFloat_MatchesReference holds formatWireFloat, the one
// formatter every value on the wire goes through, to the reference HTTP
// API's own (util/jsonutil.MarshalFloat, through the parity oracle): exponent
// form below 1e-6 and from 1e21 in magnitude, positional between, and -0
// keeping its sign.
func TestFormatWireFloat_MatchesReference(t *testing.T) {
	t.Parallel()
	for _, v := range []float64{
		1e21, -1e21, 1e-7, -1e-7, math.Copysign(0, -1), 0, 1e-6, -1e-6,
		999999999999999999999, 999999999999999900000, math.Nextafter(1e-6, 0), math.Nextafter(1e21, 0),
		1, -2.5, 0.1, 123456789.125, 1e300, 5e-324, math.MaxFloat64,
		math.Inf(1), math.Inf(-1), math.NaN(),
	} {
		want, err := strconv.Unquote(string(oracle.WireFloat(v)))
		if err != nil {
			t.Fatal(err)
		}
		if got := formatWireFloat(v); got != want {
			t.Errorf("formatWireFloat(%v) = %q, reference %q", v, got, want)
		}
	}
}
