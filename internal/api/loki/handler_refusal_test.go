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
	// Loki checks the "one" operand for duplicates where the other operand
	// holds no series at all, and at a step where it holds none.
	{
		name:  "one-to-one with no left stream",
		query: `count_over_time({job="none"}[5m]) * on() count_over_time({job="api"}[5m])`,
		guard: chplan.ManyToManyMatchMessage,
		want:  lokiDuplicateRight,
	},
	{
		name:  "group_left with no left stream",
		query: `count_over_time({job="none"}[5m]) * on(job) group_left() count_over_time({job="api"}[5m])`,
		guard: chplan.ManyToManyMatchMessage,
		want:  lokiDuplicateRight,
	},
	{
		name:  "group_right with no right stream",
		query: `count_over_time({job="api"}[5m]) * on(job) group_right() count_over_time({job="none"}[5m])`,
		guard: chplan.ManyToManyMatchLeftMessage,
		want:  lokiDuplicateLeft,
	},
	{
		name:  "a comparison with no left stream",
		query: `count_over_time({job="none"}[5m]) > on(job) count_over_time({job="api"}[5m])`,
		guard: chplan.ManyToManyMatchMessage,
		want:  lokiDuplicateRight,
	},
	{
		name:  "an aggregation by a label outside the match, with no right stream",
		query: `sum by (job, env) (count_over_time({job="api"}[5m])) * on(job) group_right() count_over_time({job="none"}[5m])`,
		guard: chplan.ManyToManyMatchLeftMessage,
		want:  lokiDuplicateLeft,
	},
	{
		name:  "topk with no left stream",
		query: `count_over_time({job="none"}[5m]) * on(job) topk by (job) (5, count_over_time({job="api"}[5m]))`,
		guard: chplan.ManyToManyMatchMessage,
		want:  lokiDuplicateRight,
	},
	{
		name:  "a left operand with samples at other steps only",
		query: `count_over_time({job="api", env="prod"}[2m] offset 5m) * on(job) count_over_time({job="api"}[5m])`,
		guard: chplan.ManyToManyMatchMessage,
		want:  lokiDuplicateRight,
	},
}

// vectorMatchAnswer is a LogQL vector-vector operation reference Loki
// answers over the two streams of vectorMatchStreams, and the number of
// series in its answer.
type vectorMatchAnswer struct {
	name   string
	query  string
	series int
}

// vectorMatchAnswers hold no duplicate on either operand. Each leaves a
// match group of its "one" operand with nothing to pair with, which must
// neither refuse the query nor add a series.
var vectorMatchAnswers = []vectorMatchAnswer{
	{
		name:   "one-to-one with no left stream",
		query:  `count_over_time({job="none"}[5m]) * on(env) count_over_time({job="api"}[5m])`,
		series: 0,
	},
	{
		name:   "one-to-one with no right stream",
		query:  `count_over_time({job="api"}[5m]) * on(job) count_over_time({job="none"}[5m])`,
		series: 0,
	},
	{
		name:   "group_right with no right stream",
		query:  `sum by (job) (count_over_time({job="api"}[5m])) * on(job) group_right() count_over_time({job="none"}[5m])`,
		series: 0,
	},
	{
		name:   "one-to-one with one right group unmatched",
		query:  `count_over_time({env="prod"}[5m]) * on(env) count_over_time({job="api"}[5m])`,
		series: 1,
	},
	{
		name:   "group_left with one right group unmatched",
		query:  `count_over_time({env="prod"}[5m]) * on(env) group_left(job) count_over_time({job="api"}[5m])`,
		series: 1,
	},
	{
		name:   "group_right with one left group unmatched",
		query:  `count_over_time({job="api"}[5m]) * on(env) group_right(job) count_over_time({env="prod"}[5m])`,
		series: 1,
	},
	{
		name:   "a bool comparison with one right group unmatched",
		query:  `count_over_time({env="prod"}[5m]) == bool on(env) count_over_time({job="api"}[5m])`,
		series: 1,
	},
	{
		name:   "on() with one series on each side",
		query:  `count_over_time({env="prod"}[5m]) * on() vector(5)`,
		series: 1,
	},
	{
		name:   "group_left on() with two left series",
		query:  `count_over_time({job="api"}[5m]) * on() group_left() vector(5)`,
		series: 2,
	},
}

// checkVectorMatchRefusals asks the server at baseURL for tc, as a range
// query over the window and as an instant query inside it, and requires
// reference Loki's HTTP 500 and text on both.
func checkVectorMatchRefusals(t *testing.T, baseURL string, tc vectorMatchRefusal) {
	t.Helper()
	askVectorMatch(t, baseURL, tc.query, func(t *testing.T, kind string, status int, raw []byte) {
		t.Helper()
		if status != http.StatusInternalServerError {
			t.Errorf("%s: status: got %d, want 500; body=%s", kind, status, raw)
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
	})
}

// checkVectorMatchAnswers is checkVectorMatchRefusals for a query reference
// Loki answers: HTTP 200 with tc.series series.
func checkVectorMatchAnswers(t *testing.T, baseURL string, tc vectorMatchAnswer) {
	t.Helper()
	askVectorMatch(t, baseURL, tc.query, func(t *testing.T, kind string, status int, raw []byte) {
		t.Helper()
		if status != http.StatusOK {
			t.Fatalf("%s: status: got %d, want 200; body=%s", kind, status, raw)
		}
		var body struct {
			Data struct {
				Result []json.RawMessage `json:"result"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("%s: decode body: %v; body=%s", kind, err, raw)
		}
		if len(body.Data.Result) != tc.series {
			t.Errorf("%s: got %d series, want %d; body=%s", kind, len(body.Data.Result), tc.series, raw)
		}
	})
}

// askVectorMatch asks the server at baseURL for query, as a range query over
// the vectorMatchBase window and as an instant query inside it, and hands
// each response to check.
func askVectorMatch(t *testing.T, baseURL, query string, check func(t *testing.T, kind string, status int, raw []byte)) {
	t.Helper()
	query = url.QueryEscape(query)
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
		check(t, kind, resp.StatusCode, raw)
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
