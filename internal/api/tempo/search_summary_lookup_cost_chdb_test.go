//go:build chdb

// chDB-backed sentinel for the cost of a search summary's lookup: the one
// statement that reads every span of the traces a search returns, so their
// summaries carry the whole trace's root and extent.
package tempo_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
)

// lookupCostDDL is the OTel-CH spans table with its dedicated ServiceName
// column and its Links Nested column.
const lookupCostDDL = `CREATE TABLE otel_traces (
    Timestamp DateTime64(9),
    TraceId String,
    SpanId String,
    ParentSpanId String,
    SpanName String,
    SpanKind LowCardinality(String),
    ServiceName LowCardinality(String),
    ResourceAttributes Map(LowCardinality(String), String),
    SpanAttributes Map(LowCardinality(String), String),
    Duration UInt64,
    StatusCode LowCardinality(String),
    StatusMessage String,
    ScopeName String,
    ScopeVersion String,
    Links Nested(TraceId String, SpanId String, TraceState String, Attributes Map(LowCardinality(String), String))
) ENGINE = MergeTree ORDER BY (ServiceName, SpanName, toDateTime(Timestamp))`

// lookupCostTraces is how many traces lookupCostSeed holds, and
// lookupCostLimit the search limit: fewer, so the lookup must read the
// returned traces alone.
const (
	lookupCostTraces = 10
	lookupCostLimit  = 3
)

// lookupCostSeed is lookupCostTraces traces of a server root and a client
// child, one second apart.
func lookupCostSeed() string {
	rows := make([]string, 0, 2*lookupCostTraces)
	for i := range lookupCostTraces {
		trace := fmt.Sprintf("f%031x", i)
		root, child := fmt.Sprintf("%016x", 2*i+1), fmt.Sprintf("%016x", 2*i+2)
		rows = append(
			rows,
			fmt.Sprintf(`(toDateTime64('2026-05-13 12:00:%02d', 9), '%s', '%s', '', 'GET /x', 'Server', 'frontend', map('service.name', 'frontend'), map('k', 'v'), 100000000, 'Unset', '', '', '', [], [], [], [])`, i, trace, root),
			fmt.Sprintf(`(toDateTime64('2026-05-13 12:00:%02d.010', 9), '%s', '%s', '%s', 'db', 'Client', 'backend', map('service.name', 'backend'), map('k', 'v'), 140000000, 'Unset', '', '', '', [], [], [], [])`, i, trace, child, root),
		)
	}
	return "INSERT INTO otel_traces VALUES " + strings.Join(rows, ",\n")
}

// argsClient records every spans-table statement a handler sends that
// ClickHouse answers, with its arguments.
type argsClient struct {
	*chclienttest.Client
	mu    sync.Mutex
	stmts []lookupCostStatement
}

type lookupCostStatement struct {
	sql  string
	args []any
}

func (c *argsClient) Query(ctx context.Context, sql string, args ...any) ([]chclient.Sample, error) {
	rows, err := c.Client.Query(ctx, sql, args...)
	if err == nil && strings.Contains(sql, "otel_traces") {
		c.mu.Lock()
		c.stmts = append(c.stmts, lookupCostStatement{sql, args})
		c.mu.Unlock()
	}
	return rows, err
}

// TestSearchSummaryLookupCost_ChDB pins what the summary lookup adds to a
// search whose own rows hold every returned trace's root: one statement,
// keyed by the returned traces' ids alone, that reads neither attribute map
// — the service comes from the dedicated ServiceName column. A lookup per
// trace, over the matched rather than the returned traces, or reading
// ResourceAttributes for every span of a trace would each fail it.
func TestSearchSummaryLookupCost_ChDB(t *testing.T) {
	c := &argsClient{Client: chclienttest.NewChDB(t)}
	c.Seed(t, lookupCostDDL)
	c.Seed(t, lookupCostSeed())
	h := tempo.New(c, schema.DefaultOTelTraces(), "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	for _, q := range []string{`{ kind = server }`, `{ kind = server } | count() > 0`, `{ } | by(name)`} {
		t.Run(q, func(t *testing.T) {
			c.mu.Lock()
			c.stmts = nil
			c.mu.Unlock()
			path := "/api/search?q=" + url.QueryEscape(q) + "&limit=" + fmt.Sprint(lookupCostLimit) + "&start=1778670000&end=1778680000"
			got := doSearch(t, srv, path).Traces
			if len(got) != lookupCostLimit {
				t.Fatalf("got %d traces, want %d", len(got), lookupCostLimit)
			}
			var lookups []lookupCostStatement
			for _, s := range c.stmts {
				if strings.Contains(s.sql, "AS `RootSpanName`") {
					lookups = append(lookups, s)
				}
			}
			if len(lookups) != 1 {
				t.Fatalf("search issued %d summary lookups, want 1", len(lookups))
			}
			lookup := lookups[0]
			for _, wide := range []string{"ResourceAttributes", "SpanAttributes"} {
				if strings.Contains(lookup.sql, wide) {
					t.Errorf("summary lookup reads %s: %s", wide, lookup.sql)
				}
			}
			returned := map[string]bool{}
			for _, tr := range got {
				returned[tr.TraceID] = true
			}
			ids := 0
			for _, a := range lookup.args {
				if s, ok := a.(string); ok && len(s) == len("f0000000000000000000000000000000") && strings.HasPrefix(s, "f") {
					ids++
					if !returned[s] {
						t.Errorf("summary lookup reads trace %s, which the search does not return", s)
					}
				}
			}
			if ids != lookupCostLimit {
				t.Errorf("summary lookup keyed by %d trace ids, want the %d returned", ids, lookupCostLimit)
			}
		})
	}
}
