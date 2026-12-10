package format_test

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/api/format"
)

func TestWireMetricName(t *testing.T) {
	cases := []struct {
		stored, want string
	}{
		{"", ""},
		{"http_requests_total", "http_requests_total"},
		{"my:metric", "my:metric"},
		// Dots and slashes the equality candidates re-expand take the
		// Prometheus-grammar spelling.
		{"http.server.duration", "http_server_duration"},
		{"cloudsql.googleapis.com/database/up", "cloudsql_googleapis_com_database_up"},
		{"k8s.pod.cpu_time", "k8s_pod_cpu_time"},
		// A character no candidate re-expands keeps the stored spelling,
		// as Prometheus advertises a UTF-8 name.
		{"métrica.ção_total", "métrica.ção_total"},
		{"compat_méta_utf8", "compat_méta_utf8"},
		{"foo-lat", "foo-lat"},
		{"1st_metric", "1st_metric"},
		{".lead", ".lead"},
		{"_.x", "_.x"},
		// Interleaved separators the candidates do not enumerate.
		{"a/b.c", "a/b.c"},
		// Past the enumeration cap only uniform separators reach back.
		{"a.b.c.d.e.f.g.h", "a_b_c_d_e_f_g_h"},
		{"a.b.c.d.e.f.g_h", "a.b.c.d.e.f.g_h"},
		// Invalid UTF-8 is read as Go reads it, a U+FFFD per invalid byte.
		{"m\xffx", "m�x"},
		{"m\xff\xfex_total", "m��x_total"},
	}
	for _, c := range cases {
		if got := format.WireMetricName(c.stored); got != c.want {
			t.Errorf("WireMetricName(%q) = %q, want %q", c.stored, got, c.want)
		}
	}
}

// TestWireMetricName_SelectedBackByEquality holds the property the
// spelling exists for: an equality matcher on the advertised name reads
// the stored name among its candidates.
func TestWireMetricName_SelectedBackByEquality(t *testing.T) {
	rng := rand.New(rand.NewPCG(4710, 1))
	for range 20000 {
		stored := randomStoredName(rng)
		if !strings.ContainsRune(stored, '�') && strings.ToValidUTF8(stored, "") != stored {
			continue
		}
		wire := format.WireMetricName(stored)
		if !slices.Contains(format.PromLabelToOTelCandidates(wire), stored) {
			t.Fatalf("WireMetricName(%q) = %q, whose equality candidates do not hold the stored name", stored, wire)
		}
	}
}

// TestMetricNameEqualityCandidates_SelectWhatTheWireNames holds the
// equality candidates of a name to their definition over random names: the
// candidates of the enumeration that are the name itself or that the wire
// spells as the name, and so never a stored name advertised under another
// spelling.
func TestMetricNameEqualityCandidates_SelectWhatTheWireNames(t *testing.T) {
	rng := rand.New(rand.NewPCG(4733, 1))
	for range 20000 {
		v := randomStoredName(rng)
		if rng.IntN(2) == 0 {
			v = format.OTelToPromMetric(v)
		}
		var want []string
		for _, c := range format.PromLabelToOTelCandidates(v) {
			if c == v || format.WireMetricName(c) == v {
				want = append(want, c)
			}
		}
		if got := format.MetricNameEqualityCandidates(v); !slices.Equal(got, want) {
			t.Fatalf("MetricNameEqualityCandidates(%q) = %q, want %q", v, got, want)
		}
	}
	for _, c := range []struct {
		v    string
		want []string
	}{
		{"http_server_duration", format.PromLabelToOTelCandidates("http_server_duration")},
		{"foo-bar_baz", []string{"foo-bar_baz"}},
		{"métrica_total", []string{"métrica_total"}},
		{"http.server.duration", []string{"http.server.duration"}},
	} {
		if got := format.MetricNameEqualityCandidates(c.v); !slices.Equal(got, c.want) {
			t.Errorf("MetricNameEqualityCandidates(%q) = %q, want %q", c.v, got, c.want)
		}
	}
}

// TestIsPromLabelCandidate_MatchesEnumeration holds the structural
// membership test to the candidate enumeration over random names, below
// and past the enumeration cap.
func TestIsPromLabelCandidate_MatchesEnumeration(t *testing.T) {
	rng := rand.New(rand.NewPCG(4710, 2))
	for range 20000 {
		stored := randomStoredName(rng)
		p := format.OTelToPromMetric(stored)
		want := slices.Contains(format.ComputePromLabelCandidatesForTest(p), stored)
		if got := format.IsPromLabelCandidateForTest(p, stored); got != want {
			t.Fatalf("isPromLabelCandidate(%q, %q) = %v; the enumeration says %v", p, stored, got, want)
		}
	}
}

// randomStoredName draws a stored metric name over an alphabet weighted to
// separators, so names cross the enumeration cap, start with a separator
// or a digit, and mix separators in and out of zone order; half of the
// names join word segments with one separator throughout, the uniform
// shape the enumeration keeps past its cap.
func randomStoredName(rng *rand.Rand) string {
	if rng.IntN(2) == 0 {
		separators := []string{".", "/", "_"}
		sep := separators[rng.IntN(len(separators))]
		segments := make([]string, 1+rng.IntN(10))
		for i := range segments {
			segments[i] = "s"
		}
		return strings.Join(segments, sep)
	}
	alphabet := []string{"a", "b", "z", "_", "_", ".", ".", "/", "/", ":", "1", "-", "é"}
	n := 1 + rng.IntN(14)
	var b strings.Builder
	for range n {
		b.WriteString(alphabet[rng.IntN(len(alphabet))])
	}
	return b.String()
}
