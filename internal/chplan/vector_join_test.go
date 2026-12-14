package chplan

import "testing"

// TestMatchNamesEqual pins MatchNames.Equal field by field: two values are
// equal only when both sides' name variability agrees and either both set
// no wire expression or both set equal ones. Each pair differs from an
// equal one in a single field, in both argument orders, so a comparison
// that skips a field or accepts one missing wire expression answers true
// for a pair this test requires to be unequal.
func TestMatchNamesEqual(t *testing.T) {
	t.Parallel()
	wire := func(name string) Expr { return &ColumnRef{Name: name} }
	cases := []struct {
		name string
		a, b MatchNames
		want bool
	}{
		{"zero values", MatchNames{}, MatchNames{}, true},
		{"left variability alone differs", MatchNames{LeftVaries: true}, MatchNames{}, false},
		{"right variability alone differs", MatchNames{}, MatchNames{RightVaries: true}, false},
		{"both variabilities agree", MatchNames{LeftVaries: true, RightVaries: true}, MatchNames{LeftVaries: true, RightVaries: true}, true},
		{"only the receiver sets a wire expression", MatchNames{Wire: wire("w")}, MatchNames{}, false},
		{"only the argument sets a wire expression", MatchNames{}, MatchNames{Wire: wire("w")}, false},
		{"equal wire expressions", MatchNames{Wire: wire("w"), LeftVaries: true}, MatchNames{Wire: wire("w"), LeftVaries: true}, true},
		{"different wire expressions", MatchNames{Wire: wire("w")}, MatchNames{Wire: wire("v")}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := c.a.Equal(c.b); got != c.want {
				t.Errorf("%+v.Equal(%+v) = %v, want %v", c.a, c.b, got, c.want)
			}
			if got := (VectorMatch{Names: c.a}).Equal(VectorMatch{Names: c.b}); got != c.want {
				t.Errorf("VectorMatch over %+v and %+v: Equal = %v, want %v", c.a, c.b, got, c.want)
			}
		})
	}
}
