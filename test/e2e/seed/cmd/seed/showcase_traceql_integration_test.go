//go:build integration

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	tcclickhouse "github.com/testcontainers/testcontainers-go/modules/clickhouse"

	"github.com/tsouza/cerberus/internal/schema/ddl"
	"github.com/tsouza/cerberus/test/containertest"
)

// showcaseDeleteCHImage is the minimum supported ClickHouse build
// (CH_MIN_SUPPORTED_IMAGE in just/common.just), on which a lightweight DELETE
// against otel_traces with proj_trace_id answers code 344.
const showcaseDeleteCHImage = "clickhouse/clickhouse-server:26.3.17.56-alpine"

const (
	showcaseDeleteDatabase = "otel"
	showcaseDeleteUser     = "cerberus"
	showcaseDeleteStartup  = 5 * time.Minute
	showcaseDeleteBudget   = 2 * time.Minute

	// showcaseStaleAge backdates the planted stale showcase rows far past
	// the 20 s margin the showcase cutoff keeps behind the freshest row.
	showcaseStaleAge = 10 * time.Minute
	// showcaseKeptAge is newer than the cutoff: the freshest showcase row the
	// seeder inserts sits 22 s behind the server clock and the cutoff a 20 s
	// margin behind that, 42 s behind the clock, so a row 25 s old stays.
	showcaseKeptAge = 25 * time.Second

	plantedStaleSpanPrefix = "5ta1e"
	plantedKeptSpanID      = "4e9700000000c0de"
	plantedForeignSpanID   = "f0e1600000000000"

	// lightweightDeleteOnProjectionCode is ClickHouse's SUPPORT_IS_DISABLED,
	// its answer to a lightweight DELETE on a table that carries a projection.
	lightweightDeleteOnProjectionCode = 344
)

// TestShowcaseTraceStaleDeleteOnProjectedTraces runs the seeder's showcase
// trace re-seed (INSERT, then the stale-row DELETE) against the otel_traces
// table cerberus creates with the trace-ID projection on, and checks that
// the DELETE succeeds and removes exactly the stale showcase rows: a
// lightweight DELETE is refused outright on a table that carries a
// projection.
func TestShowcaseTraceStaleDeleteOnProjectedTraces(t *testing.T) {
	conn := startShowcaseDeleteClickHouse(t)
	ctx, cancel := context.WithTimeout(context.Background(), showcaseDeleteBudget)
	defer cancel()

	cfg := ddl.Config{Database: showcaseDeleteDatabase, TraceIDProjectionEnabled: true}
	if err := ddl.ApplyWithConfig(ctx, conn, cfg, []ddl.Signal{ddl.Traces}); err != nil {
		t.Fatalf("apply traces schema: %v", err)
	}
	var createSQL string
	if err := conn.QueryRow(ctx, "SHOW CREATE TABLE "+tracesTable).Scan(&createSQL); err != nil {
		t.Fatalf("show create table: %v", err)
	}
	if !strings.Contains(createSQL, "PROJECTION proj_trace_id") {
		t.Fatalf("%s carries no proj_trace_id projection, so this test cannot reach the refusal:\n%s", tracesTable, createSQL)
	}

	// Two stale showcase rows, one showcase row inside the margin, and one
	// stale row of the base fixture, which this DELETE does not own.
	plant := func(traceID, spanID string, age time.Duration) {
		t.Helper()
		err := conn.Exec(ctx, `INSERT INTO otel_traces (Timestamp, TraceId, SpanId, SpanName, ServiceName)
SELECT now64(9) - toIntervalMillisecond({age_ms:UInt64}), {trace:String}, {span:String}, 'planted', 'planted'`,
			clickhouse.Named("age_ms", fmt.Sprint(age.Milliseconds())),
			clickhouse.Named("trace", traceID), clickhouse.Named("span", spanID))
		if err != nil {
			t.Fatalf("plant %s/%s: %v", traceID, spanID, err)
		}
	}
	const showcaseTrace = "b0000000000000000000000000000001"
	plant(showcaseTrace, plantedStaleSpanPrefix+"00000000001", showcaseStaleAge)
	plant("b0000000000000000000000000000002", plantedStaleSpanPrefix+"00000000002", showcaseStaleAge)
	plant(showcaseTrace, plantedKeptSpanID, showcaseKeptAge)
	plant("a0000000000000000000000000000001", plantedForeignSpanID, showcaseStaleAge)

	// The control: this server refuses the lightweight DELETE the seeder used
	// to send, so the re-seed below is what makes the difference.
	err := conn.Exec(ctx, `DELETE FROM otel_traces WHERE TraceId LIKE 'b00000000000000000000000000000%'`)
	var ex *clickhouse.Exception
	if !errors.As(err, &ex) || ex.Code != lightweightDeleteOnProjectionCode {
		t.Fatalf("lightweight DELETE on the projected %s answered %v, want code %d", tracesTable, err, lightweightDeleteOnProjectionCode)
	}

	if err := insertShowcaseTraces(ctx, conn); err != nil {
		t.Fatalf("showcase re-seed on a projected otel_traces: %v", err)
	}

	count := func(where string) uint64 {
		t.Helper()
		var n uint64
		if err := conn.QueryRow(ctx, "SELECT count() FROM otel_traces WHERE "+where).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", where, err)
		}
		return n
	}
	if n := count("startsWith(SpanId, '" + plantedStaleSpanPrefix + "')"); n != 0 {
		t.Errorf("%d stale showcase rows survived the DELETE, want 0", n)
	}
	if n := count("SpanId = '" + plantedKeptSpanID + "'"); n != 1 {
		t.Errorf("the showcase row inside the margin: %d rows, want 1", n)
	}
	if n := count("SpanId = '" + plantedForeignSpanID + "'"); n != 1 {
		t.Errorf("the stale base-fixture row outside the showcase range: %d rows, want 1", n)
	}
	// Each row of the seeder's VALUES list opens with its own Timestamp; an
	// event's Timestamp sits inside an array instead.
	inserted := uint64(strings.Count(insertShowcaseTracesSQL, "(now64(9) - INTERVAL"))
	if n := count("SpanName != 'planted'"); n != inserted {
		t.Errorf("the tick's own showcase rows: %d, want the %d it inserted", n, inserted)
	}
}

// startShowcaseDeleteClickHouse starts showcaseDeleteCHImage and returns a
// connection to its otel database.
func startShowcaseDeleteClickHouse(t *testing.T) driver.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), showcaseDeleteStartup)
	defer cancel()

	container, err := tcclickhouse.Run(
		ctx, showcaseDeleteCHImage,
		tcclickhouse.WithUsername(showcaseDeleteUser),
		tcclickhouse.WithPassword(showcaseDeleteUser),
		tcclickhouse.WithDatabase(showcaseDeleteDatabase),
	)
	containertest.Cleanup(t, container)
	if err != nil {
		t.Fatalf("start clickhouse: %v", err)
	}
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("host: %v", err)
	}
	port, err := container.MappedPort(ctx, "9000/tcp")
	if err != nil {
		t.Fatalf("port: %v", err)
	}
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{host + ":" + port.Port()},
		Auth: clickhouse.Auth{Database: showcaseDeleteDatabase, Username: showcaseDeleteUser, Password: showcaseDeleteUser},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	return conn
}
