package prom

import (
	"testing"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestWireHistogramBase pins that a classic histogram's family is spelled
// the way its companion series are: the base of the wire spelling of each
// companion, even where the base alone spells otherwise.
func TestWireHistogramBase(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelMetrics()
	cases := []struct{ base, want string }{
		{"http_server_duration", "http_server_duration"},
		{"spell.hist.seconds", "spell_hist_seconds"},
		{"spell-lat", "spell-lat"},
		// Six dots: the base alone is spelled in the grammar, each companion,
		// one separator more, past the candidates' cap, as stored.
		{"q.w.e.r.t.y.u", "q.w.e.r.t.y.u"},
		{"a.b.c.d.e.f.g.h", "a.b.c.d.e.f.g.h"},
	}
	for _, c := range cases {
		got := wireHistogramBase(c.base, s)
		if got != c.want {
			t.Errorf("wireHistogramBase(%q) = %q, want %q", c.base, got, c.want)
		}
		for _, companion := range wireSyntheticNames(c.base, s) {
			if len(companion) <= len(got) || companion[:len(got)] != got {
				t.Errorf("companion %q of %q is not spelled under its family %q", companion, c.base, got)
			}
		}
	}
	if format.WireMetricName("q.w.e.r.t.y.u") == "q.w.e.r.t.y.u" {
		t.Fatal("the capped base's own spelling no longer differs from its companions'; the case above tests nothing")
	}
}
