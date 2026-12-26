package loki_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
)

// Reference Loki's texts for the vector-vector operations it refuses,
// written out so that no test compares cerberus's text with itself.
// TestVectorMatchRefusalTextMatchesUpstream checks them against Loki's
// engine.
const (
	lokiDuplicateRight = "found duplicate series on the right hand-side;many-to-many matching not allowed: matching labels must be unique on one side"
	lokiDuplicateLeft  = "found duplicate series on the left hand-side;many-to-many matching not allowed: matching labels must be unique on one side"
	lokiManyToOne      = "multiple matches for labels: many-to-one matching must be explicit (group_left/group_right)"
	lokiGroupingLabels = "multiple matches for labels: grouping labels must ensure unique matches"
)

// vectorMatchRefusal is a LogQL vector-vector operation reference Loki
// refuses over the two streams of vectorMatchStreams, the guard message
// ClickHouse raises for it, and Loki's text.
type vectorMatchRefusal struct {
	name  string
	query string
	guard string
	want  string
}

// vectorMatchStreams are the two streams every vectorMatchRefusals query
// reads, each holding one line at vectorMatchBase plus one minute. They
// share `job`.
var vectorMatchStreams = []map[string]string{
	{"job": "api", "env": "prod"},
	{"job": "api", "env": "dev"},
}

// vectorMatchBase is the start of the ten-minute window the
// vectorMatchRefusals queries are asked over.
var vectorMatchBase = time.Date(2026, 5, 11, 6, 0, 0, 0, time.UTC)

var vectorMatchRefusals = []vectorMatchRefusal{
	{
		name:  "vector() with a duplicated right operand",
		query: `vector(5) * on() count_over_time({job="api"}[5m])`,
		guard: chplan.ManyToManyMatchMessage,
		want:  lokiDuplicateRight,
	},
	{
		name:  "one-to-one with both operands duplicated",
		query: `rate({job="api"}[5m]) + on(job) rate({job="api"}[5m])`,
		guard: chplan.ManyToManyMatchMessage,
		want:  lokiDuplicateRight,
	},
	{
		name:  "group_left with a duplicated right operand",
		query: `count_over_time({job="api"}[5m]) / on(job) group_left(env) count_over_time({job="api"}[5m])`,
		guard: chplan.ManyToManyMatchMessage,
		want:  lokiDuplicateRight,
	},
	{
		name:  "group_right with a duplicated left operand",
		query: `count_over_time({job="api"}[5m]) / on(job) group_right(env) count_over_time({job="api"}[5m])`,
		guard: chplan.ManyToManyMatchLeftMessage,
		want:  lokiDuplicateLeft,
	},
	{
		name: "a duplicated left operand beside a join guarded on the right",
		query: `count_over_time({job="api"}[5m]) * on(job) group_right() ` +
			`(count_over_time({job="api"}[5m]) * on(job) group_left() count_over_time({job="api", env="prod"}[5m]))`,
		guard: chplan.ManyToManyMatchLeftMessage,
		want:  lokiDuplicateLeft,
	},
	{
		name:  "one-to-one with two left series matching one right series",
		query: `count_over_time({job="api"}[5m]) * on() vector(5)`,
		guard: chplan.MultipleMatchesMessage,
		want:  lokiManyToOne,
	},
	{
		name:  "group_left with two results of one label set",
		query: `count_over_time({job="api"}[5m]) * on(job) group_left(env) sum by (job) (count_over_time({job="api"}[5m]))`,
		guard: chplan.GroupingLabelsMessage,
		want:  lokiGroupingLabels,
	},
	{
		name:  "group_right with two results of one label set",
		query: `sum by (job) (count_over_time({job="api"}[5m])) * on(job) group_right(env) count_over_time({job="api"}[5m])`,
		guard: chplan.GroupingLabelsMessage,
		want:  lokiGroupingLabels,
	},
}

// checkVectorMatchRefusals asks the server at baseURL for tc, as a range
// query over the window and as an instant query inside it, and requires
// reference Loki's HTTP 500 and text on both.
func checkVectorMatchRefusals(t *testing.T, baseURL string, tc vectorMatchRefusal) {
	t.Helper()
	query := url.QueryEscape(tc.query)
	for kind, target := range map[string]string{
		"range": fmt.Sprintf("/loki/api/v1/query_range?query=%s&start=%d&end=%d&step=60",
			query, vectorMatchBase.UnixNano(), vectorMatchBase.Add(10*time.Minute).UnixNano()),
		"instant": fmt.Sprintf("/loki/api/v1/query?query=%s&time=%d",
			query, vectorMatchBase.Add(3*time.Minute).UnixNano()),
	} {
		resp, err := http.Get(baseURL + target)
		if err != nil {
			t.Fatalf("%s: GET: %v", kind, err)
		}
		raw, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("%s: read body: %v", kind, err)
		}
		if resp.StatusCode != http.StatusInternalServerError {
			t.Errorf("%s: status: got %d, want 500; body=%s", kind, resp.StatusCode, raw)
		}
		var body struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("%s: decode body: %v; body=%s", kind, err, raw)
		}
		if body.Error != tc.want {
			t.Errorf("%s: error: got %q, want %q", kind, body.Error, tc.want)
		}
	}
}

// TestQuery_VectorMatchRefusals pins the status and text the Loki head
// gives each vector-join guard, over a querier that raises the guard.
// TestQuery_VectorMatchRefusals_ChDB is the round trip that has ClickHouse
// raise it.
func TestQuery_VectorMatchRefusals(t *testing.T) {
	t.Parallel()

	for _, tc := range vectorMatchRefusals {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newServer(&stubQuerier{err: &chclient.ThrowIfError{
				Message: tc.guard,
				Cause:   &clickhouse.Exception{Code: 395, Message: tc.guard},
			}})
			t.Cleanup(srv.Close)
			checkVectorMatchRefusals(t, srv.URL, tc)
		})
	}
}
