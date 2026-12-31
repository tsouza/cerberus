package promql

import (
	"reflect"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestPhiArg_Computed: a kernel's scalar arguments are computed as soon as one
// of them is, whichever it is.
func TestPhiArg_Computed(t *testing.T) {
	t.Parallel()

	literal, column := &chplan.LitFloat{V: 1}, &chplan.ColumnRef{Name: "v"}
	for name, tc := range map[string]struct {
		arg  phiArg
		want bool
	}{
		"literal level":       {phiArg{lit: 0.5}, false},
		"computed level":      {phiArg{expr: column}, true},
		"literal bounds":      {phiArg{fraction: &chplan.HistogramFraction{Lower: literal, Upper: literal}}, false},
		"computed lower only": {phiArg{fraction: &chplan.HistogramFraction{Lower: column, Upper: literal}}, true},
		"computed upper only": {phiArg{fraction: &chplan.HistogramFraction{Lower: literal, Upper: column}}, true},
	} {
		if got := tc.arg.computed(); got != tc.want {
			t.Errorf("%s: computed = %v, want %v", name, got, tc.want)
		}
	}
}

// TestHistogramKindsNamed_ReadsEveryMatcher: a matcher that rules no kind out
// (one of another label, or a pattern of unbounded names) leaves the matchers
// after it to be read.
func TestHistogramKindsNamed_ReadsEveryMatcher(t *testing.T) {
	t.Parallel()

	job := labels.MustNewMatcher(labels.MatchEqual, "job", "api")
	unbounded := labels.MustNewMatcher(labels.MatchRegexp, model.MetricNameLabel, "a.*")
	bucket := labels.MustNewMatcher(labels.MatchRegexp, model.MetricNameLabel, "a_bucket|b_bucket")
	bare := labels.MustNewMatcher(labels.MatchRegexp, model.MetricNameLabel, "a|b")
	for name, tc := range map[string]struct {
		matchers        []*labels.Matcher
		classic, native bool
	}{
		"no name":                      {[]*labels.Matcher{job}, true, true},
		"unbounded names":              {[]*labels.Matcher{unbounded}, true, true},
		"buckets after another label":  {[]*labels.Matcher{job, bucket}, true, false},
		"bare names after a label":     {[]*labels.Matcher{job, bare}, false, true},
		"buckets after an open range":  {[]*labels.Matcher{unbounded, bucket}, true, false},
		"bare names after an open one": {[]*labels.Matcher{unbounded, bare}, false, true},
	} {
		classic, native := histogramKindsNamed(tc.matchers)
		if classic != tc.classic || native != tc.native {
			t.Errorf("%s: classic %v, native %v; want %v, %v", name, classic, native, tc.classic, tc.native)
		}
	}
}

// TestHistogramAggShape_RatePerSecond: a rate divides by the window the
// reference reads, which reaches beyond the window the shape reads at either
// end.
func TestHistogramAggShape_RatePerSecond(t *testing.T) {
	t.Parallel()

	shape := histogramAggShape{windowFn: rateWindowFn, windowRange: time.Minute, startBeyond: 10 * time.Second, endBeyond: 5 * time.Second}
	const readSeconds = 75
	if got, ok := shape.ratePerSecond().(*chplan.LitFloat); !ok || got.V != readSeconds {
		t.Errorf("a rate's divisor = %v, want %d s", got, readSeconds)
	}
	shape.windowFn = increaseWindowFn
	if got := shape.ratePerSecond(); got != nil {
		t.Errorf("an increase divides by %v, want no divisor", got)
	}
}

// TestHistogramAggGroupBy_Without: `without ()` removes nothing, so it groups
// by the whole identity, and a named label is removed from it.
func TestHistogramAggGroupBy_Without(t *testing.T) {
	t.Parallel()

	identity := &chplan.ColumnRef{Name: "Attributes"}
	for name, tc := range map[string]struct {
		grouping []string
		want     chplan.Expr
	}{
		"nothing": {nil, identity},
		"a label": {[]string{"job"}, &chplan.MapWithoutKeys{Map: identity, Keys: []string{"job"}}},
	} {
		keys, _, _ := histogramAggGroupBy(&parser.AggregateExpr{Without: true, Grouping: tc.grouping}, identity, schema.DefaultOTelMetrics())
		if len(keys) != 1 || !reflect.DeepEqual(keys[0], tc.want) {
			t.Errorf("without %s: grouped by %#v, want %#v", name, keys, tc.want)
		}
	}
}
