package promqlanswer

import (
	"math"
	"testing"
	"time"
)

// TestRender pins the text every failing comparison prints: one indented
// line per sample, labels in Prometheus's notation, the timestamp in
// milliseconds and the shortest exact value, NaN included, or a native
// histogram's count and sum.
func TestRender(t *testing.T) {
	got := Render([]Sample{
		{labels: map[string]string{"__name__": "m", "b": "2", "a": "1"}, tMillis: 1767225900000, value: 0.1},
		{labels: map[string]string{"x_y": "9"}, tMillis: 1767225960000, value: math.NaN()},
		{labels: map[string]string{"h": "1"}, tMillis: 1767225960000, histogram: &histogramDigest{count: 4, sum: 2.5}},
	})
	const want = "  {__name__=\"m\", a=\"1\", b=\"2\"} @1767225900000 = 0.1\n" +
		"  {x_y=\"9\"} @1767225960000 = NaN\n" +
		"  {h=\"1\"} @1767225960000 = histogram{count=4, sum=2.5}"
	if got != want {
		t.Fatalf("Render answered\n%s\nwant\n%s", got, want)
	}
}

// TestHoldsSubSecondSample pins which mixed-precision windows hold series a's
// sample at 30.5 s: the five-minute windows that end at 30.5 s and after,
// up to 5m30.5s, and only on series a.
func TestHoldsSubSecondSample(t *testing.T) {
	sample := Start.Add(mixedPrecisionSubSecondSample)
	for _, c := range []struct {
		series string
		end    time.Time
		want   bool
	}{
		{"a", sample, true},
		{"a", Start.Add(5 * time.Minute), true},
		{"a", sample.Add(mixedPrecisionWindow - time.Millisecond), true},
		{"a", sample.Add(mixedPrecisionWindow), false},
		{"a", Start.Add(6 * time.Minute), false},
		{"a", sample.Add(-time.Millisecond), false},
		{"b", Start.Add(5 * time.Minute), false},
	} {
		s := Sample{labels: map[string]string{"series": c.series}, tMillis: c.end.UnixMilli()}
		if got := holdsSubSecondSample(s); got != c.want {
			t.Errorf("series %s, window ending %s: holds the sub-second sample = %t, want %t",
				c.series, c.end.Sub(Start), got, c.want)
		}
	}
}
