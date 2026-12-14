package main

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"
)

// TestMetricNameFollowUps_StartDoesNotWait pins that starting a follow-up
// whose mutation never finishes returns at once, so the schema hook flips
// readiness without waiting on it, and that the pending tables are
// published until the follow-up reports none.
func TestMetricNameFollowUps_StartDoesNotWait(t *testing.T) {
	const startBudget = time.Second
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tables := []string{"otel_metrics_sum"}
	reports := make(chan func([]string), 1)
	var m metricNameFollowUps
	start := time.Now()
	m.startRun(ctx, slog.New(slog.DiscardHandler), tables, func(ctx context.Context, report func([]string)) {
		reports <- report
		<-ctx.Done()
	})
	if elapsed := time.Since(start); elapsed > startBudget {
		t.Fatalf("start waited %s on a follow-up that never finishes", elapsed)
	}
	if got := m.Pending(); !slices.Equal(got, tables) {
		t.Errorf("Pending = %v, want %v", got, tables)
	}
	report := <-reports
	report(nil)
	if got := m.Pending(); got == nil || len(got) != 0 {
		t.Errorf("Pending after the follow-up finished = %#v, want an empty list", got)
	}
}

// TestMetricNameFollowUps_NilAndEmpty pins the degenerate cases: a nil holder
// reports an empty list, and an empty follow-up starts nothing.
func TestMetricNameFollowUps_NilAndEmpty(t *testing.T) {
	var nilHolder *metricNameFollowUps
	if got := nilHolder.Pending(); got == nil || len(got) != 0 {
		t.Errorf("nil Pending = %#v, want an empty list", got)
	}
	var m metricNameFollowUps
	m.startRun(t.Context(), slog.New(slog.DiscardHandler), nil, func(context.Context, func([]string)) {
		t.Error("an empty follow-up started a run")
	})
	if got := m.Pending(); len(got) != 0 {
		t.Errorf("Pending = %v, want none", got)
	}
}
