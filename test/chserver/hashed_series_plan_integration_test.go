//go:build integration

package chserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/loki"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// hashedSeriesPlanQueries are set operations between aggregations by several
// labels over a window that keeps its series under their hash. ClickHouse
// pushes the filter of a set operation down through the aggregation and
// substitutes every expression it passes, so each read of a grouped label
// multiplies the statement the planner holds.
var hashedSeriesPlanQueries = []string{
	`max by (service_name,job,pod) (max_over_time({service_name=~".+"} | logfmt | unwrap duration(d) [5m])) ` +
		`unless max by (service_name,job,pod) (count_over_time({service_name=~".+"}[5m]))`,
	`max by (service_name,k8s_pod_name,detected_level) (last_over_time({service_name=~".+"} | logfmt | unwrap duration(d) | TraceId!="t1" [1m])) ` +
		`unless min without (service_name) (bytes_over_time({service_name=~".+"}[1m]))`,
	`max by (service_name,job,k8s_pod_name,detected_level,trace_id) (max_over_time({service_name=~".+"} | logfmt | unwrap duration(d) [5m])) ` +
		`unless max by (service_name,job,k8s_pod_name,detected_level,trace_id) (count_over_time({service_name=~".+"} | logfmt [5m]))`,
}

// hashedSeriesPlanMemory is the memory each query may take. They take up to
// 174, 128 and 383 MiB with each grouped label read once, by its own name; with
// a label searched for among its dotted names again the second takes 575 MiB
// and the others more than 1 GiB.
const hashedSeriesPlanMemory = 480 << 20

// The seed is hashedSeriesPlanRows lines hashedSeriesPlanStep apart: the
// memory of a statement over so few is the planner's.
const (
	hashedSeriesPlanRows    = 70
	hashedSeriesPlanStep    = 4 * time.Second
	hashedSeriesPlanTimeout = 2 * time.Minute
)

var hashedSeriesPlanStart = time.Date(2026, 5, 20, 12, 0, 0, 0, time.UTC)

// TestSetOperationOverHashedSeriesPlanMemory runs hashedSeriesPlanQueries on
// the oldest LTS line cerberus supports and the line its releases are measured
// on, each with hashedSeriesPlanMemory as its memory limit, and requires an
// answer.
func TestSetOperationOverHashedSeriesPlanMemory(t *testing.T) {
	for _, image := range loadedFieldsBuilds {
		t.Run(image, func(t *testing.T) {
			ctx := context.Background()
			s := startServer(ctx, t, image)
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Logs}); err != nil {
				t.Fatalf("apply the logs schema: %v", err)
			}
			s.exec(ctx, t, `INSERT INTO otel_logs (Timestamp, TraceId, ServiceName, Body, ResourceAttributes) `+
				`SELECT toDateTime64(?, 9) + toIntervalNanosecond(number * ?), concat('t', toString(number % 7)), `+
				`concat('svc-', toString(number % 3)), concat('d=', toString(number), 'ms'), `+
				`map('job', concat('j', toString(number % 2)), 'pod', concat('p', toString(number % 4)), `+
				`'k8s.pod.name', concat('k', toString(number % 5))) FROM numbers(?)`,
				hashedSeriesPlanStart, hashedSeriesPlanStep.Nanoseconds(), hashedSeriesPlanRows)
			for _, query := range hashedSeriesPlanQueries {
				t.Run(query, func(t *testing.T) {
					client := s.client(t, adminUser, adminPassword, chclient.Config{MaxQueryMemoryBytes: hashedSeriesPlanMemory, QueryTimeout: hashedSeriesPlanTimeout})
					mux := http.NewServeMux()
					loki.New(client, schema.DefaultOTelLogs(), nil).Mount(mux)
					ctx, cancel := context.WithTimeout(ctx, hashedSeriesPlanTimeout)
					defer cancel()
					end := hashedSeriesPlanStart.Add(hashedSeriesPlanRows * hashedSeriesPlanStep)
					params := url.Values{"query": {query}, "time": {strconv.FormatInt(end.UnixNano(), 10)}}
					rec := httptest.NewRecorder()
					mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/query?"+params.Encode(), nil).WithContext(ctx))
					if rec.Code != http.StatusOK {
						t.Errorf("under %d bytes: HTTP %d: %s", int64(hashedSeriesPlanMemory), rec.Code, rec.Body.String())
					}
				})
			}
		})
	}
}
