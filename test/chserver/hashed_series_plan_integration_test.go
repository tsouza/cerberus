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
// labels over a window that keeps its series under their hash, and the memory
// each may take. ClickHouse pushes the filter of a set operation down through
// the aggregation and substitutes every expression it passes, so a label
// resolved again above the window that resolved it multiplies the statement
// the planner holds. The bounds are above what each statement takes with the
// labels resolved once (263 and 575 MiB on 26.8) and below what it takes with
// them resolved twice (2 GiB, and more than 6 GiB).
var hashedSeriesPlanQueries = map[string]int64{
	`max by (service_name,job,pod) (max_over_time({service_name=~".+"} | logfmt | unwrap duration(d) [5m])) ` +
		`unless max by (service_name,job,pod) (count_over_time({service_name=~".+"}[5m]))`: 512 << 20,
	`max by (service_name,k8s_pod_name,detected_level) (last_over_time({service_name=~".+"} | logfmt | unwrap duration(d) | TraceId!="t1" [1m])) ` +
		`unless min without (service_name) (bytes_over_time({service_name=~".+"}[1m]))`: 1 << 30,
}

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
// on, each under its bound as the query's memory limit, and requires an answer.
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
			for query, bound := range hashedSeriesPlanQueries {
				t.Run(query, func(t *testing.T) {
					client := s.client(t, adminUser, adminPassword, chclient.Config{MaxQueryMemoryBytes: bound, QueryTimeout: hashedSeriesPlanTimeout})
					mux := http.NewServeMux()
					loki.New(client, schema.DefaultOTelLogs(), nil).Mount(mux)
					ctx, cancel := context.WithTimeout(ctx, hashedSeriesPlanTimeout)
					defer cancel()
					end := hashedSeriesPlanStart.Add(hashedSeriesPlanRows * hashedSeriesPlanStep)
					params := url.Values{"query": {query}, "time": {strconv.FormatInt(end.UnixNano(), 10)}}
					rec := httptest.NewRecorder()
					mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/query?"+params.Encode(), nil).WithContext(ctx))
					if rec.Code != http.StatusOK {
						t.Errorf("under %d bytes: HTTP %d: %s", bound, rec.Code, rec.Body.String())
					}
				})
			}
		})
	}
}
