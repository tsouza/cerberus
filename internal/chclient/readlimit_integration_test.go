//go:build integration

package chclient_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tcclickhouse "github.com/testcontainers/testcontainers-go/modules/clickhouse"

	"github.com/tsouza/cerberus/internal/chclient"
)

// readLimitContainerBudget bounds the container start plus the probes.
const readLimitContainerBudget = 5 * time.Minute

// TestReadLimit_RealClickHouse runs statements a real ClickHouse refuses
// for a read limit — `max_rows_to_read` (code 158, TOO_MANY_ROWS) and
// `max_bytes_to_read` (code 307, TOO_MANY_BYTES), the settings a user's
// settings profile carries — through both data-plane paths (the eager
// Query and the streaming QueryCursor), and requires each refusal to
// surface as a *chclient.ReadLimitError naming the limit, the error every
// API head answers as a 422.
//
// The limits ride the statement's own SETTINGS clause: ClickHouse applies
// a profile's settings and a statement's identically, and the refusal it
// raises is the same exception.
//
//	go test -tags=integration -count=1 -run TestReadLimit_RealClickHouse ./internal/chclient/
func TestReadLimit_RealClickHouse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), readLimitContainerBudget)
	defer cancel()

	container, err := tcclickhouse.Run(
		ctx,
		"clickhouse/clickhouse-server:25.9-alpine",
		tcclickhouse.WithUsername("cerberus"),
		tcclickhouse.WithPassword("cerberus"),
		tcclickhouse.WithDatabase("otel"),
	)
	if err != nil {
		t.Fatalf("start clickhouse: %v", err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("host: %v", err)
	}
	port, err := container.MappedPort(ctx, "9000/tcp")
	if err != nil {
		t.Fatalf("port: %v", err)
	}
	client, err := chclient.New(chclient.Config{
		Addr:     host + ":" + port.Port(),
		Database: "otel",
		Username: "cerberus",
		Password: "cerberus",
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	// Sample-shaped rows over a source far larger than either limit, read
	// in small blocks so a limit can trip after the first rows streamed.
	const sampleRows = `SELECT '' AS MetricName, map('k', 'v') AS Attributes,
		toDateTime64(number, 9) AS TimeUnix, toFloat64(number) AS Value
		FROM numbers(10000000) SETTINGS max_block_size = 1000, `
	for _, tc := range []struct {
		name     string
		settings string
		limit    string
	}{
		{"max_rows_to_read refuses with code 158", "max_rows_to_read = 100000", "max_rows_to_read"},
		{"max_bytes_to_read refuses with code 307", "max_bytes_to_read = 100000", "max bytes"},
	} {
		t.Run(tc.name+" on Query", func(t *testing.T) {
			_, err := client.Query(ctx, sampleRows+tc.settings)
			requireReadLimit(t, err, tc.limit)
		})
		t.Run(tc.name+" on QueryCursor", func(t *testing.T) {
			cur, err := client.QueryCursor(ctx, sampleRows+tc.settings)
			if err == nil {
				for cur.Next() {
				}
				err = cur.Err()
				_ = cur.Close()
			}
			requireReadLimit(t, err, tc.limit)
		})
	}
}

func requireReadLimit(t *testing.T, err error, limit string) {
	t.Helper()
	var rl *chclient.ReadLimitError
	if !errors.As(err, &rl) {
		t.Fatalf("err = %v; want a *chclient.ReadLimitError", err)
	}
	if !errors.Is(err, chclient.ErrReadLimitExceeded) {
		t.Errorf("errors.Is(err, ErrReadLimitExceeded) = false")
	}
	if !strings.Contains(rl.Limit, limit) {
		t.Errorf("Limit = %q; want it to name %q", rl.Limit, limit)
	}
}
