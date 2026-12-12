package chsql

import (
	"math"
	"strconv"
	"strings"
	"testing"
)

// TestFloatLiteralText pins that every finite double renders as numeric
// text ClickHouse's parser accepts (no longer than
// chMaxNumberLiteralLength) and that the text parses back to the same
// double, including the smallest subnormal, whose positional form is too
// long, and the largest finite double, whose positional form is not.
func TestFloatLiteralText(t *testing.T) {
	for _, tc := range []struct {
		v    float64
		want string
	}{
		{v: 0.5, want: "0.5"},
		{v: 4.9e-324, want: "5e-324"},
		{v: -4.9e-324, want: "-5e-324"},
		{v: 2.2250738585072014e-308, want: "2.2250738585072014e-308"},
		{v: 1e-310, want: "0." + strings.Repeat("0", 309) + "1"},
		{v: math.MaxFloat64},
	} {
		got := floatLiteralText(tc.v)
		if len(got) > chMaxNumberLiteralLength {
			t.Errorf("floatLiteralText(%v) = %d characters, past ClickHouse's %d", tc.v, len(got), chMaxNumberLiteralLength)
		}
		if tc.want != "" && got != tc.want {
			t.Errorf("floatLiteralText(%v) = %q, want %q", tc.v, got, tc.want)
		}
		back, err := strconv.ParseFloat(got, 64)
		if err != nil || back != tc.v {
			t.Errorf("floatLiteralText(%v) = %q parses back to %v (%v)", tc.v, got, back, err)
		}
	}
}
