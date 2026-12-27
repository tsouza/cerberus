//go:build integration

package chserver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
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
// multiplies the statement the planner holds. The labels are stored under
// their own names or under dotted ones. A nested operation has its filter pass two aggregations.
var hashedSeriesPlanQueries = []string{
	`max by (service_name,job,pod) (max_over_time({service_name=~".+"} | logfmt | unwrap duration(d) [5m])) ` +
		`unless max by (service_name,job,pod) (count_over_time({service_name=~".+"}[5m]))`,
	`max by (service_name,k8s_pod_name,detected_level) (last_over_time({service_name=~".+"} | logfmt | unwrap duration(d) | TraceId!="t1" [1m])) ` +
		`unless min without (service_name) (bytes_over_time({service_name=~".+"}[1m]))`,
	`max by (service_name,job,k8s_pod_name,detected_level,trace_id) (max_over_time({service_name=~".+"} | logfmt | unwrap duration(d) [5m])) ` +
		`unless max by (service_name,job,k8s_pod_name,detected_level,trace_id) (count_over_time({service_name=~".+"} | logfmt [5m]))`,

	hashedMax(hashedPlainLabels[:3], ``) + ` unless ` + hashedCount(hashedPlainLabels[:3], ``),
	`(` + hashedMax(hashedPlainLabels[:3], ``) + ` unless ` + hashedCount(hashedPlainLabels[:3], ``) + `) unless ` + hashedCount(hashedPlainLabels[:3], `| logfmt`),
	hashedMax(hashedPlainLabels, ``) + ` unless ` + hashedCount(hashedPlainLabels, ``),
	`(` + hashedMax(hashedPlainLabels, ``) + ` unless ` + hashedCount(hashedPlainLabels, ``) + `) unless ` + hashedCount(hashedPlainLabels, `| logfmt`),
	hashedMax(hashedPlainLabels, `without (msg)`) + ` unless ` + hashedCount(hashedPlainLabels, ``),
}

// hashedPlainLabels are stored under their own names.
var hashedPlainLabels = []string{"job", "pod", "env", "region", "zone", "team", "tier", "app"}

// hashedMax is an aggregation by labels over an unwrapped value, whose error
// samples have labels of their own, and hashedCount one over the lines.
func hashedMax(labels []string, inner string) string {
	return `max by (` + strings.Join(labels, ",") + `) (max_over_time({service_name=~".+"} | logfmt | unwrap duration(d) [5m]) ` + inner + `)`
}

func hashedCount(labels []string, stages string) string {
	return `max by (` + strings.Join(labels, ",") + `) (count_over_time({service_name=~".+"} ` + stages + ` [5m]))`
}

// hashedSeriesPlanMemory is the memory each query may take. Where the key reads
// each grouped label once they take up to 140 MiB; where the labels of an error
// sample read it again, the three with eight labels pass this limit.
const hashedSeriesPlanMemory = 256 << 20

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
			var plain strings.Builder
			for i, label := range hashedPlainLabels {
				fmt.Fprintf(&plain, `'%s', concat('%s', toString(number %% %d)), `, label, label, 2+i%4)
			}
			s.exec(ctx, t, `INSERT INTO otel_logs (Timestamp, TraceId, ServiceName, Body, ResourceAttributes) `+
				`SELECT toDateTime64(?, 9) + toIntervalNanosecond(number * ?), concat('t', toString(number % 7)), `+
				`concat('svc-', toString(number % 3)), concat('d=', toString(number), 'ms'), `+
				`map(`+plain.String()+`'k8s.pod.name', concat('k', toString(number % 5))) FROM numbers(?)`,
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
