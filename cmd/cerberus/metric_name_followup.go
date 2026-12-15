package main

import (
	"context"
	"log/slog"
	"slices"
	"sync/atomic"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
	"github.com/tsouza/cerberus/internal/telemetry"
)

// metricNameFollowUps publishes the metrics tables whose schema ALTERs a
// running ddl.FollowUp still holds, waiting on a MetricName retype's
// mutation: /info reports them as clickhouse.metricNameRetypesPending and the
// cerberus_schema_metric_name_retypes_pending gauge counts them. A nil
// *metricNameFollowUps runs no follow-up.
type metricNameFollowUps struct {
	pending atomic.Pointer[[]string]
}

// Pending returns the tables the follow-up still holds; empty, never nil,
// when there are none.
func (m *metricNameFollowUps) Pending() []string {
	if m == nil {
		return []string{}
	}
	p := m.pending.Load()
	if p == nil {
		return []string{}
	}
	return slices.Clone(*p)
}

// start runs a schema apply's ddl.FollowUp in the background over conn,
// publishing the tables it holds until it finishes or ctx ends, and which
// tables the stored-`le` index serves on leIndex. It never waits on the
// follow-up, so readiness does not either. A follow-up with nothing to do
// starts nothing.
func (m *metricNameFollowUps) start(ctx context.Context, logger *slog.Logger, conn driver.Conn, followUp ddl.FollowUp, leIndex *schema.LeIndex) {
	followUp = followUp.PublishingLeIndex(leIndex)
	if m == nil || followUp.Idle() {
		return
	}
	m.startRun(ctx, logger, followUp.Tables(), func(ctx context.Context, report func([]string)) {
		followUp.Run(ctx, conn, report)
	})
}

// startRun publishes tables and starts run in the background, publishing
// what it reports.
func (m *metricNameFollowUps) startRun(ctx context.Context, logger *slog.Logger, tables []string, run func(context.Context, func([]string))) {
	m.publish(ctx, tables)
	if len(tables) > 0 {
		logger.Info(
			"schema ready; a MetricName retype is still rewriting replicated metrics tables, "+
				"whose own ALTERs are added in the background once it finishes",
			"tables", tables,
		)
	}
	go run(ctx, func(pending []string) { m.publish(ctx, pending) })
}

// publish stores pending and records its size on the gauge.
func (m *metricNameFollowUps) publish(ctx context.Context, pending []string) {
	pending = slices.Clone(pending)
	if pending == nil {
		pending = []string{}
	}
	m.pending.Store(&pending)
	telemetry.RecordSchemaMetricNameRetypesPending(ctx, len(pending))
}
