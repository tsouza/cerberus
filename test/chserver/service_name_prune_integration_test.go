//go:build integration

package chserver

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/loki"
	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/chsqltest"
	"github.com/tsouza/cerberus/internal/preflight"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// servicePruneBuilds are the minimum supported line and a current one.
var servicePruneBuilds = []string{classicBuild263, classicBuild268}

// The seed: servicePruneServices services of servicePruneRows rows each, whose
// name is in the ServiceName column, then rows whose column is empty,
// servicePruneMapRows of them naming servicePruneTarget in the attribute map
// and servicePruneUnnamedRows naming no service. Each service fills several
// granules, so a read pruned to one service is a small part of the table.
const (
	servicePruneServices    = 8
	servicePruneRows        = 32_768 // four 8192-row granules
	servicePruneTarget      = "svc-3"
	servicePruneMapRows     = 1_000
	servicePruneUnnamedRows = 500
	servicePruneTotalRows   = servicePruneServices*servicePruneRows + servicePruneMapRows + servicePruneUnnamedRows
)

// servicePruneEvalTime is the instant every query evaluates at; every row
// lies one minute before it, so the time bounds prune nothing.
var servicePruneEvalTime = time.Date(2026, time.May, 14, 11, 4, 0, 0, time.UTC)

// servicePruneProbes are the matchers, the rows each selects and whether its
// read is pruned to the services it names. A negated matcher and a regex
// with no finite set of values accept any service, so they read every row.
var servicePruneProbes = []struct {
	matcher string
	rows    int
	pruned  bool
}{
	{`service_name="svc-3"`, servicePruneRows + servicePruneMapRows, true},
	{`service_name=~"svc-3|svc-4"`, 2*servicePruneRows + servicePruneMapRows, true},
	{`service_name=""`, servicePruneUnnamedRows, true},
	{`service_name!="svc-3"`, servicePruneTotalRows - servicePruneRows - servicePruneMapRows, false},
	{`service_name=~"svc-3.*"`, servicePruneRows + servicePruneMapRows, false},
}

// TestServiceNameMatcherPrunesOnTheSortingKey asks both heads for the rows of
// each servicePruneProbes matcher through the production handlers, on the logs
// table cerberus provisions and on the metrics table the OpenTelemetry
// exporter creates, both of whose sorting keys order the rows by ServiceName.
// Every answer counts the rows the matcher selects, whichever of the column
// and the attribute map names the service. A matcher that accepts a finite
// set of services reads fewer than half of the table's rows.
func TestServiceNameMatcherPrunesOnTheSortingKey(t *testing.T) {
	for _, image := range servicePruneBuilds {
		t.Run(image, func(t *testing.T) {
			ctx := context.Background()
			s := startServer(ctx, t, image)
			set, _, err := chopt.Resolve(chopt.Config{Optimizations: chopt.SelectionAuto, Mode: chopt.Permissive}, s.version)
			if err != nil {
				t.Fatalf("resolve auto on %s: %v", s.version, err)
			}
			seedServicePrune(ctx, t, s)
			client := s.client(t, adminUser, adminPassword, chclient.Config{})
			res := preflight.Run(ctx, client, preflight.Requirements{
				Database: serverDB,
				Metrics:  schema.DefaultOTelMetrics(), Logs: schema.DefaultOTelLogs(), Traces: schema.DefaultOTelTraces(),
				Signals: preflight.Signals{Metrics: true, Logs: true},
			})
			if res.Fatal != nil {
				t.Fatalf("requirements check: %v", res.Fatal)
			}
			cell := chsql.NewSchemaStrategiesCell(res.Strategies)
			choptwire.SetServerStrategies(cell, set)

			mux := http.NewServeMux()
			ph := prom.New(client, schema.DefaultOTelMetrics(), nil)
			ph.Lowerers = choptwire.RangeLowerers(set)
			ph.Strategies = cell
			ph.Mount(mux)
			lh := loki.New(client, schema.DefaultOTelLogs(), nil)
			lh.Strategies = cell
			lh.Mount(mux)

			for _, p := range servicePruneProbes {
				t.Run("promql/"+p.matcher, func(t *testing.T) {
					checkServicePrune(ctx, t, s, mux, "/api/v1/query", fmt.Sprintf(`count(service_probe{%s})`, p.matcher), p.rows, p.pruned)
				})
				t.Run("logql/"+p.matcher, func(t *testing.T) {
					checkServicePrune(ctx, t, s, mux, "/loki/api/v1/query",
						fmt.Sprintf(`sum(count_over_time({deploy="a", %s}[5m]))`, p.matcher), p.rows, p.pruned)
				})
			}
		})
	}
}

// checkServicePrune serves query at path and checks it counts rows and reads
// fewer than half of the table exactly when pruned.
func checkServicePrune(ctx context.Context, t *testing.T, s *server, mux http.Handler, path, query string, rows int, pruned bool) {
	t.Helper()
	s.dropConditionCache(ctx, t)
	qid := "service-prune-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	var body struct {
		Data struct {
			Result []struct {
				Value [2]any `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	params := url.Values{"query": {query}, "time": {strconv.FormatInt(servicePruneEvalTime.Unix(), 10)}}
	serveJSON(chclient.WithQueryID(ctx, qid), t, mux, path+"?"+params.Encode(), &body)
	if len(body.Data.Result) != 1 || body.Data.Result[0].Value[1] != strconv.Itoa(rows) {
		t.Errorf("%s answered %v; want one sample of %d", query, body.Data.Result, rows)
	}
	s.flushLogs(ctx, t)
	var readRows uint64
	if err := s.admin.Conn().QueryRow(ctx,
		"SELECT read_rows FROM system.query_log WHERE type = 'QueryFinish' AND query_id = ?", qid).Scan(&readRows); err != nil {
		t.Fatalf("read query_log for %s: %v", qid, err)
	}
	t.Logf("%s: %s read %d of %d rows", s.version, query, readRows, servicePruneTotalRows)
	if got := readRows < servicePruneTotalRows/2; got != pruned {
		t.Errorf("%s read %d of %d rows; want it pruned to the services it names: %v", query, readRows, servicePruneTotalRows, pruned)
	}
}

// seedServicePrune creates the logs table cerberus provisions and the metrics
// tables the exporter does, and fills one log line and one counter series per
// seeded row.
func seedServicePrune(ctx context.Context, t *testing.T, s *server) {
	t.Helper()
	if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Logs}); err != nil {
		t.Fatalf("apply the logs schema: %v", err)
	}
	stmts, err := chsqltest.UpstreamDateTimeMetricsDDL(serverDB)
	if err != nil {
		t.Fatalf("render the exporter's metrics DDL: %v", err)
	}
	for _, stmt := range stmts {
		s.exec(ctx, t, stmt)
	}
	at := servicePruneEvalTime.Add(-time.Minute)
	// The services' rows come first, then the map-named rows, then the
	// unnamed ones.
	const (
		namedRows = servicePruneServices * servicePruneRows
		column    = `if(number < ?, concat('svc-', toString(number % ?)), '')`
		attribute = `mapFilter((k, v) -> v != '', map('deploy', 'a', 'service.name', if(number >= ? AND number < ?, ?, '')))`
	)
	args := []any{namedRows, servicePruneServices, namedRows, namedRows + servicePruneMapRows, servicePruneTarget, at, servicePruneTotalRows}
	s.exec(ctx, t, `INSERT INTO otel_logs (ServiceName, ResourceAttributes, Timestamp, Body) `+
		`SELECT `+column+`, `+attribute+`, toDateTime64(?, 9), 'line' FROM numbers(?)`, args...)
	s.exec(ctx, t, `INSERT INTO otel_metrics_gauge (ServiceName, Attributes, TimeUnix, MetricName, Value) `+
		`SELECT `+column+`, mapConcat(map('n', toString(number)), `+attribute+`), ?, 'service_probe', 1 FROM numbers(?)`, args...)
	for _, table := range []string{"otel_logs", "otel_metrics_gauge"} {
		s.exec(ctx, t, "OPTIMIZE TABLE "+table+" FINAL")
	}
}
