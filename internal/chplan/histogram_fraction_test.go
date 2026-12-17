package chplan

import "testing"

// TestHistogramFractionEqual pins HistogramFraction.Equal: two nil values
// are equal, a nil value equals no bounds, and two values are equal only
// when both bounds are.
func TestHistogramFractionEqual(t *testing.T) {
	t.Parallel()
	frac := func(lower, upper float64) *HistogramFraction {
		return &HistogramFraction{Lower: &LitFloat{V: lower}, Upper: &LitFloat{V: upper}}
	}
	for _, tc := range []struct {
		name string
		f, o *HistogramFraction
		want bool
	}{
		{name: "both nil", want: true},
		{name: "nil against bounds", o: frac(0, 1), want: false},
		{name: "bounds against nil", f: frac(0, 1), want: false},
		{name: "equal bounds", f: frac(0, 1), o: frac(0, 1), want: true},
		{name: "lower differs", f: frac(0, 1), o: frac(0.5, 1), want: false},
		{name: "upper differs", f: frac(0, 1), o: frac(0, 2), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.f.Equal(tc.o); got != tc.want {
				t.Errorf("Equal = %v, want %v", got, tc.want)
			}
		})
	}
}
