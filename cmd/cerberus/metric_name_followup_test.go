package main

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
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
// reports an empty list and starts nothing, and a follow-up with nothing to
// do starts nothing.
func TestMetricNameFollowUps_NilAndEmpty(t *testing.T) {
	var nilHolder *metricNameFollowUps
	if got := nilHolder.Pending(); got == nil || len(got) != 0 {
		t.Errorf("nil Pending = %#v, want an empty list", got)
	}
	nilHolder.start(t.Context(), slog.New(slog.DiscardHandler), nil, ddl.FollowUp{}, &schema.LeIndex{})
	var m metricNameFollowUps
	m.start(t.Context(), slog.New(slog.DiscardHandler), nil, ddl.FollowUp{}, &schema.LeIndex{})
	if m.pending.Load() != nil {
		t.Error("a follow-up with nothing to do started a run")
	}
	if got := m.Pending(); len(got) != 0 {
		t.Errorf("Pending = %v, want none", got)
	}
}

// TestMetricNameFollowUps_LeIndexOnlyRun pins that a follow-up holding no
// MetricName work still runs, to watch the stored-`le` index, publishing no
// pending retype.
func TestMetricNameFollowUps_LeIndexOnlyRun(t *testing.T) {
	ran := make(chan struct{})
	var m metricNameFollowUps
	m.startRun(t.Context(), slog.New(slog.DiscardHandler), nil, func(context.Context, func([]string)) {
		close(ran)
	})
	select {
	case <-ran:
	case <-time.After(time.Minute):
		t.Fatal("a follow-up with no MetricName work did not run")
	}
	if got := m.Pending(); got == nil || len(got) != 0 {
		t.Errorf("Pending = %#v, want an empty list", got)
	}
}
