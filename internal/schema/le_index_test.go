package schema

import (
	"slices"
	"testing"
)

func TestLeIndex(t *testing.T) {
	var none *LeIndex
	if none.Serves("otel_metrics_gauge") {
		t.Error("a nil LeIndex serves a table")
	}
	if got := none.Pending(); got == nil || len(got) != 0 {
		t.Errorf("nil Pending() = %#v; want an empty, non-nil slice", got)
	}

	x := &LeIndex{}
	if x.Serves("otel_metrics_gauge") {
		t.Error("the zero LeIndex serves a table")
	}
	if got := x.Pending(); got == nil || len(got) != 0 {
		t.Errorf("zero Pending() = %#v; want an empty, non-nil slice", got)
	}

	served := []string{"otel_metrics_gauge"}
	pending := []string{"otel_metrics_sum", "otel_metrics_histogram"}
	x.Store(served, pending)
	served[0] = "mutated"
	pending[0] = "mutated"
	if !x.Serves("otel_metrics_gauge") || x.Serves("otel_metrics_sum") || x.Serves("mutated") {
		t.Errorf("Serves does not follow the stored tables")
	}
	got := x.Pending()
	if want := []string{"otel_metrics_sum", "otel_metrics_histogram"}; !slices.Equal(got, want) {
		t.Errorf("Pending() = %v; want %v", got, want)
	}
	got[0] = "mutated"
	if x.Pending()[0] != "otel_metrics_sum" {
		t.Error("Pending() returned the stored slice, not a copy")
	}

	x.Store([]string{"otel_metrics_gauge", "otel_metrics_sum"}, nil)
	if !x.Serves("otel_metrics_sum") {
		t.Error("a later Store did not replace the served tables")
	}
	if got := x.Pending(); got == nil || len(got) != 0 {
		t.Errorf("Pending() with none pending = %#v; want an empty, non-nil slice", got)
	}
}
