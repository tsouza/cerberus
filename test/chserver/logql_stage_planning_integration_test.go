//go:build integration

package chserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/loki"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// stagePlanningBaseline is one parser and the label filter every query of
// TestLogQLStagesPlanInLinearTime ends in.
const stagePlanningBaseline = `sum by (n) (count_over_time({service_name="stages"} | logfmt | n!="3" [5m]))`

// The bounds of TestLogQLStagesPlanInLinearTime. A query runs
// stagePlanningRounds times and its cheapest run counts. It may take
// stagePlanningMaxBaselines times the baseline's CPU and peak at
// stagePlanningMaxMemory. The queries take about three times the baseline and
// 6 MB; with each stage a column of its own they take 24 times and more, and
// up to 85 MB.
const (
	stagePlanningRounds       = 3
	stagePlanningMaxBaselines = 8
	stagePlanningMaxMemory    = 12 << 20
)

// stagePlanningLines are the table's rows: planning does not depend on them,
// so what a statement costs over so few is its planning.
const stagePlanningLines = 20

var stagePlanningEnd = time.Date(2026, time.May, 14, 11, 0, 0, 0, time.UTC)

// TestLogQLStagesPlanInLinearTime bounds what a server spends on a label
// filter behind several stages that each read the labels before them more than
// once: three renames between parsers, and an ordinary query of a parser, a
// rename of two labels, a line_format and a second parser. ClickHouse visits
// a filter's condition once per path from it to a value, so with each stage a
// column of its own these plan for seconds over a table of a few rows.
func TestLogQLStagesPlanInLinearTime(t *testing.T) {
	ctx := context.Background()
	for _, image := range classicKernelBlockBuilds {
		t.Run(image, func(t *testing.T) {
			s := startServer(ctx, t, image)
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Logs}); err != nil {
				t.Fatalf("apply the logs schema: %v", err)
			}
			s.exec(ctx, t, fmt.Sprintf("INSERT INTO otel_logs (Timestamp, ServiceName, SeverityText, Body, ResourceAttributes) "+
				"SELECT toDateTime64(%d, 9) - toIntervalSecond(number + 1), 'stages', 'info', "+
				"if(number %% 2 = 0, concat('n=', toString(number %% 5), ' a=1 b=2 d=3 msg=\"x y\"'), "+
				"concat('{\"level\":\"warn\",\"service\":\"api\",\"msg\":\"n=', toString(number %% 5), ' a=1\"}')), "+
				"map('service.name', 'stages') FROM numbers(%d)", stagePlanningEnd.Unix(), stagePlanningLines))
			h := loki.New(s.client(t, adminUser, adminPassword, chclient.Config{}), schema.DefaultOTelLogs(), nil)
			mux := http.NewServeMux()
			h.Mount(mux)

			baseline := s.runStagePlanning(ctx, t, mux, stagePlanningBaseline)
			t.Logf("%s: baseline: %d us of CPU, peak %d bytes", s.version, baseline.cpu, baseline.peak)
			for _, tc := range []struct{ name, query string }{
				{"three renames", `sum by (n) (count_over_time({service_name="stages"} | logfmt | label_format m1=a | logfmt | label_format m2=b | logfmt | label_format m3=d | logfmt | n!="3" [5m]))`},
				{"json, rename, line_format, logfmt", `sum by (n) (count_over_time({service_name="stages"} | json | label_format lvl=level, svc=service | line_format "{{.msg}}" | logfmt | n!="3" [5m]))`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					got := s.runStagePlanning(ctx, t, mux, tc.query)
					t.Logf("%s: %s: %d us of CPU, peak %d bytes", s.version, tc.query, got.cpu, got.peak)
					if got.series == 0 {
						t.Errorf("%s answers no series", tc.query)
					}
					if limit := stagePlanningMaxBaselines * baseline.cpu; got.cpu > limit {
						t.Errorf("%s: %s takes %d us of CPU, over %d, %d times the baseline's", s.version, tc.query, got.cpu, limit, stagePlanningMaxBaselines)
					}
					if got.peak > stagePlanningMaxMemory {
						t.Errorf("%s: %s peaks at %d bytes, over %d", s.version, tc.query, got.peak, stagePlanningMaxMemory)
					}
				})
			}
		})
	}
}

// stagePlanningRun is what a query cost at its cheapest of
// stagePlanningRounds runs, and the series it answered.
type stagePlanningRun struct {
	cpu, peak uint64
	series    int
}

// runStagePlanning serves query at stagePlanningEnd through mux.
func (s *server) runStagePlanning(ctx context.Context, t *testing.T, mux http.Handler, query string) stagePlanningRun {
	t.Helper()
	var best stagePlanningRun
	for round := range stagePlanningRounds {
		id := "stage-planning-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		runCtx := chclient.WithQuerySetting(chclient.WithQueryID(ctx, id), "max_untracked_memory", 0)
		var body struct {
			Data struct {
				Result []json.RawMessage `json:"result"`
			} `json:"data"`
		}
		serveJSON(runCtx, t, mux, "/loki/api/v1/query?"+url.Values{
			"query": {query}, "time": {strconv.FormatInt(stagePlanningEnd.UnixNano(), 10)},
		}.Encode(), &body)
		s.flushLogs(ctx, t)
		run := stagePlanningRun{
			cpu:    s.profileEvent(ctx, t, id, "UserTimeMicroseconds") + s.profileEvent(ctx, t, id, "SystemTimeMicroseconds"),
			peak:   s.peakMemory(ctx, t, id),
			series: len(body.Data.Result),
		}
		if round == 0 || run.cpu < best.cpu {
			best = run
		}
	}
	return best
}
