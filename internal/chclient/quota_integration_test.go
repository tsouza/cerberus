//go:build integration

package chclient_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcclickhouse "github.com/testcontainers/testcontainers-go/modules/clickhouse"

	"github.com/tsouza/cerberus/internal/chclient"
)

// quotaContainerBudget bounds the container start plus the probes.
const quotaContainerBudget = 5 * time.Minute

// quotaUser is the ClickHouse user the quota is assigned to; its name must
// never reach a refusal's text.
const quotaUser = "quota_probe_user"

// quotaInterval is the quota's interval, in seconds as ClickHouse prints it.
const (
	quotaInterval        = time.Hour
	quotaIntervalPrinted = "3600s"
)

// TestQuota_RealClickHouse connects as a ClickHouse user whose quota allows
// 100 bytes read per hour and runs statements that read more, through both
// data-plane paths (the eager Query and the streaming QueryCursor). Each
// refusal (code 201, QUOTA_EXCEEDED) must surface as a *chclient.QuotaError
// naming the resource that fired and the interval, never the user, and
// carrying the interval's end within one interval from now: the Retry-After
// every API head answers the 429 with.
//
//	go test -tags=integration -count=1 -run TestQuota_RealClickHouse ./internal/chclient/
func TestQuota_RealClickHouse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), quotaContainerBudget)
	defer cancel()

	container, err := tcclickhouse.Run(
		ctx,
		"clickhouse/clickhouse-server:25.9-alpine",
		tcclickhouse.WithUsername("cerberus"),
		tcclickhouse.WithPassword("cerberus"),
		tcclickhouse.WithDatabase("otel"),
		// The admin user creates the quota user and its quota.
		testcontainers.WithEnv(map[string]string{"CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT": "1"}),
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
	addr := host + ":" + port.Port()
	admin, err := chclient.New(chclient.Config{Addr: addr, Database: "otel", Username: "cerberus", Password: "cerberus"})
	if err != nil {
		t.Fatalf("connect as admin: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	for _, ddl := range []string{
		"CREATE USER " + quotaUser + " IDENTIFIED WITH plaintext_password BY 'quota'",
		"GRANT SELECT ON *.* TO " + quotaUser,
		"CREATE QUOTA quota_probe FOR INTERVAL 1 hour MAX read_bytes = 100 TO " + quotaUser,
	} {
		if err := admin.Exec(ctx, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	client, err := chclient.New(chclient.Config{Addr: addr, Database: "otel", Username: quotaUser, Password: "quota"})
	if err != nil {
		t.Fatalf("connect as %s: %v", quotaUser, err)
	}
	t.Cleanup(func() { _ = client.Close() })

	const sampleRows = `SELECT '' AS MetricName, map('k', 'v') AS Attributes,
		toDateTime64(number, 9) AS TimeUnix, toFloat64(number) AS Value
		FROM numbers(10000000) SETTINGS max_block_size = 1000`
	t.Run("Query", func(t *testing.T) {
		_, err := client.Query(ctx, sampleRows)
		requireQuota(t, err)
	})
	t.Run("QueryCursor", func(t *testing.T) {
		cur, err := client.QueryCursor(ctx, sampleRows)
		if err == nil {
			for cur.Next() {
			}
			err = cur.Err()
			_ = cur.Close()
		}
		requireQuota(t, err)
	})
}

func requireQuota(t *testing.T, err error) {
	t.Helper()
	var qe *chclient.QuotaError
	if !errors.As(err, &qe) {
		t.Fatalf("err = %v; want a *chclient.QuotaError", err)
	}
	if !errors.Is(err, chclient.ErrQuotaExceeded) {
		t.Errorf("errors.Is(err, ErrQuotaExceeded) = false")
	}
	if !strings.HasPrefix(qe.Resource, "read_bytes = ") || !strings.HasSuffix(qe.Resource, "/100") {
		t.Errorf("Resource = %q; want the read_bytes usage over its limit of 100", qe.Resource)
	}
	if qe.Interval != quotaIntervalPrinted {
		t.Errorf("Interval = %q; want %q", qe.Interval, quotaIntervalPrinted)
	}
	if strings.Contains(qe.Error(), quotaUser) || strings.Contains(chclient.SafeMessage(err), quotaUser) {
		t.Errorf("the refusal names the ClickHouse user: %q", chclient.SafeMessage(err))
	}
	now := time.Now()
	if retry := chclient.RetryAfterUntil(qe.End, now); retry <= 0 || time.Duration(retry)*time.Second > quotaInterval {
		t.Errorf("End = %s, a Retry-After of %ds from %s; want one within the %s interval", qe.End, retry, now, quotaInterval)
	}
}
