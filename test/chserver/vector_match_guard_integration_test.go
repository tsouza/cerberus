//go:build integration

package chserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/loki"
	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// matchGuardSteps and matchGuardStep are the range each query is also asked
// over, ending at the instant matchGuardEval.
const (
	matchGuardSteps = 3
	matchGuardStep  = time.Minute
)

var matchGuardEval = time.Date(2026, time.May, 14, 11, 0, 0, 0, time.UTC)

// matchGuardSeries is the seed: guard_one has one series per instance, and
// guard_two two, both equal to guard_one's on instance a and neither on
// instance b. guard_zone tells two series of one instance apart by the
// label a group_left(zone) overwrites.
var matchGuardSeries = []oracle.Series{
	matchGuardSample(1, "__name__", "guard_one", "instance", "a"),
	matchGuardSample(5, "__name__", "guard_one", "instance", "b"),
	matchGuardSample(1, "__name__", "guard_two", "instance", "a", "job", "api"),
	matchGuardSample(1, "__name__", "guard_two", "instance", "a", "job", "web"),
	matchGuardSample(2, "__name__", "guard_two", "instance", "b", "job", "api"),
	matchGuardSample(7, "__name__", "guard_two", "instance", "b", "job", "web"),
	matchGuardSample(1, "__name__", "guard_zone", "instance", "a", "zone", "x"),
	matchGuardSample(1, "__name__", "guard_zone", "instance", "a", "zone", "y"),
}

// matchGuardSample is a series of the labels in pairs holding value at every
// step a query of the test reads.
func matchGuardSample(value float64, pairs ...string) oracle.Series {
	s := oracle.Series{Labels: map[string]string{}}
	for i := 0; i < len(pairs); i += 2 {
		s.Labels[pairs[i]] = pairs[i+1]
	}
	for step := matchGuardSteps; step >= 0; step-- {
		at := matchGuardEval.Add(-time.Duration(step) * matchGuardStep)
		s.Points = append(s.Points, oracle.Point{TMillis: at.UnixMilli(), Value: value})
	}
	return s
}

// matchGuardJoins are the vector matches the test asks. The first group pairs
// a match group holding two series and the reference refuses each of them;
// the reference answers every one of the second.
var matchGuardJoins = []string{
	`guard_one == on (instance) guard_two`,
	`guard_one{instance="b"} == on (instance) guard_two`,
	`guard_one{instance="b"} == on (instance) group_left guard_two`,
	`guard_two == on (instance) group_right guard_one{instance="b"}`,
	`guard_one != on (instance) guard_two`,
	`guard_one > on (instance) guard_two`,
	`guard_one <= on (instance) guard_two`,
	`guard_one == bool on (instance) guard_two`,
	`guard_one * on (instance) guard_two`,
	`guard_two == on (instance) guard_one`,
	`guard_one == on (instance) group_left guard_two`,
	`guard_two == on (instance) group_right guard_one`,
	`guard_two < on (instance) group_right guard_one`,
	`guard_zone == on (instance) group_left (zone) guard_one`,

	`guard_two == on (instance) group_left guard_one`,
	`guard_one == on (instance) group_right guard_two`,
	`guard_two > on (instance) group_left guard_one`,
	`guard_two{job="web"} != on (instance) guard_one`,
}

// matchGuardFilters wrap a match in what makes ClickHouse filter its rows
// before or inside the join: nothing, a set operation, a comparison of the
// result, a further match; or in what lets it answer without reading them, a
// match with an operand it knows is small and that turns out empty.
var matchGuardFilters = []string{
	`%s`,
	`(%s) or guard_one`,
	`(%s) > 100`,
	`(%s) == 1`,
	`count(%s)`,
	`(%s) and on (instance) guard_one{instance="b"}`,
	`(%s) * on (instance) group_left guard_one`,
	`max_over_time((%s)[2m:1m])`,
	`(vector(1) > 2) + on (instance) (%s)`,
}

// TestVectorMatchGuard_ReferenceRefusals asks vector matches whose match
// groups hold more than one series, under filters ClickHouse can apply before
// it joins, and requires what the reference answers: a refusal wherever it
// refuses, the same samples wherever it answers. The server's planner decides
// where a filter runs, so each build is asked.
func TestVectorMatchGuard_ReferenceRefusals(t *testing.T) {
	for _, image := range []string{classicBuild263, classicBuild268} {
		t.Run(image, func(t *testing.T) {
			ctx := context.Background()
			s := startServer(ctx, t, image)
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Metrics}); err != nil {
				t.Fatalf("apply the metrics schema: %v", err)
			}
			for _, series := range matchGuardSeries {
				labels := map[string]string{}
				for k, v := range series.Labels {
					if k != "__name__" {
						labels[k] = v
					}
				}
				for _, p := range series.Points {
					s.exec(ctx, t, `INSERT INTO otel_metrics_gauge (MetricName, Attributes, TimeUnix, Value) VALUES (?, ?, fromUnixTimestamp64Milli(?), ?)`,
						series.Labels["__name__"], labels, p.TMillis, p.Value)
				}
			}
			mux := http.NewServeMux()
			prom.New(s.client(t, adminUser, adminPassword, chclient.Config{}), schema.DefaultOTelMetrics(), nil).Mount(mux)

			refused, answered := 0, 0
			for _, join := range matchGuardJoins {
				for _, filter := range matchGuardFilters {
					for _, step := range []time.Duration{0, matchGuardStep} {
						q := oracle.Query{Expr: fmt.Sprintf(filter, join), Start: matchGuardEval, End: matchGuardEval, Step: step}
						if step > 0 {
							q.Start = matchGuardEval.Add(-(matchGuardSteps - 1) * matchGuardStep)
						}
						want, wantErr := oracle.Evaluate(t, matchGuardSeries, q)
						status, got := matchGuardAnswer(ctx, t, mux, q)
						switch {
						case wantErr != nil:
							refused++
							if status != http.StatusUnprocessableEntity {
								t.Errorf("%s (step %s) answers status %d %v; the reference refuses it: %v", q.Expr, step, status, got, wantErr)
							}
						case status != http.StatusOK:
							t.Errorf("%s (step %s) answers status %d %v; the reference answers %v", q.Expr, step, status, got, want)
						default:
							answered++
							if reference := matchGuardSamples(want); !slices.Equal(got, reference) {
								t.Errorf("%s (step %s) answers %v; the reference %v", q.Expr, step, got, reference)
							}
						}
					}
				}
			}
			if refused == 0 || answered == 0 {
				t.Fatalf("the reference refused %d queries and answered %d; the test needs both", refused, answered)
			}
		})
	}
}

// matchGuardAnswer serves q and returns the status with the answer's samples,
// or with the error of a refusal.
func matchGuardAnswer(ctx context.Context, t *testing.T, mux http.Handler, q oracle.Query) (int, []string) {
	t.Helper()
	params := url.Values{"query": {q.Expr}}
	path := "/api/v1/query"
	if q.IsRange() {
		path = "/api/v1/query_range"
		params.Set("start", strconv.FormatInt(q.Start.Unix(), 10))
		params.Set("end", strconv.FormatInt(q.End.Unix(), 10))
		params.Set("step", strconv.FormatFloat(q.Step.Seconds(), 'f', -1, 64))
	} else {
		params.Set("time", strconv.FormatInt(q.Start.Unix(), 10))
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"?"+params.Encode(), nil).WithContext(ctx))
	var body struct {
		Error string
		Data  struct {
			Result []struct {
				Metric map[string]string
				Value  *[2]any
				Values [][2]any
			}
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: decode %q: %v", q.Expr, rec.Body, err)
	}
	if rec.Code != http.StatusOK {
		return rec.Code, []string{body.Error}
	}
	out := []string{}
	for _, series := range body.Data.Result {
		points := series.Values
		if series.Value != nil {
			points = append(points, *series.Value)
		}
		for _, p := range points {
			out = append(out, fmt.Sprintf("%v@%v=%v", series.Metric, p[0], p[1]))
		}
	}
	slices.Sort(out)
	return rec.Code, out
}

// matchGuardSamples renders the reference's samples as matchGuardAnswer does.
func matchGuardSamples(results []oracle.Result) []string {
	out := []string{}
	for _, r := range results {
		seconds := float64(r.TMillis) / float64(time.Second/time.Millisecond)
		out = append(out, fmt.Sprintf("%v@%v=%v", r.Labels, seconds, strconv.FormatFloat(r.Value, 'f', -1, 64)))
	}
	slices.Sort(out)
	return out
}

// logMatchGuardOne and logMatchGuardTwo count log lines into one series per
// app and into one per app and pod: two of app a.
const (
	logMatchGuardOne = `sum by (app) (count_over_time({service_name="guard"}[5m]))`
	logMatchGuardTwo = `sum by (app, pod) (count_over_time({service_name="guard"}[5m]))`
)

// TestVectorMatchGuard_LogQLRefusals asks LogQL comparisons whose match group
// holds two series, under filters ClickHouse can apply before it joins. Loki's
// vectorBinop (pkg/logql/evaluator.go) refuses the group before it compares a
// pair, so each query must answer Loki's error.
func TestVectorMatchGuard_LogQLRefusals(t *testing.T) {
	const (
		duplicateRight  = "found duplicate series on the right hand-side;many-to-many matching not allowed: matching labels must be unique on one side"
		multipleMatches = "multiple matches for labels: many-to-one matching must be explicit (group_left/group_right)"
	)
	for _, image := range []string{classicBuild263, classicBuild268} {
		t.Run(image, func(t *testing.T) {
			ctx := context.Background()
			s := startServer(ctx, t, image)
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Logs}); err != nil {
				t.Fatalf("apply the logs schema: %v", err)
			}
			for _, stream := range []map[string]string{{"app": "a", "pod": "1"}, {"app": "a", "pod": "2"}, {"app": "b", "pod": "3"}} {
				s.exec(ctx, t, `INSERT INTO otel_logs (Timestamp, ServiceName, Body, ResourceAttributes) VALUES (?, 'guard', 'line', ?)`,
					matchGuardEval.Add(-matchGuardStep), stream)
			}
			mux := http.NewServeMux()
			loki.New(s.client(t, adminUser, adminPassword, chclient.Config{}), schema.DefaultOTelLogs(), nil).Mount(mux)
			for _, tc := range []struct{ query, want string }{
				{logMatchGuardOne + ` == on (app) ` + logMatchGuardTwo, duplicateRight},
				{logMatchGuardTwo + ` == on (app) ` + logMatchGuardOne, multipleMatches},
				{logMatchGuardOne + ` > on (app) ` + logMatchGuardTwo, duplicateRight},
			} {
				for _, filter := range []string{`%s`, `(%s) > 100`, `(%s) == 1`, `(%s) or vector(1)`, `count(%s)`} {
					query := fmt.Sprintf(filter, tc.query)
					params := url.Values{"query": {query}, "time": {strconv.FormatInt(matchGuardEval.Unix(), 10)}}
					rec := httptest.NewRecorder()
					mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/query?"+params.Encode(), nil).WithContext(ctx))
					if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), tc.want) {
						t.Errorf("%s answers status %d %s; Loki refuses it: %s", query, rec.Code, rec.Body, tc.want)
					}
				}
			}
		})
	}
}
