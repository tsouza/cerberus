package tempo

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/schema"
)

// sqlRecordingQuerier answers as pipelineStubQuerier does and records every
// statement it is asked.
type sqlRecordingQuerier struct {
	mu   sync.Mutex
	sqls []string
}

func (q *sqlRecordingQuerier) record(sql string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sqls = append(q.sqls, sql)
}

func (q *sqlRecordingQuerier) Query(ctx context.Context, sql string, args ...any) ([]chclient.Sample, error) {
	q.record(sql)
	return pipelineStubQuerier{}.Query(ctx, sql, args...)
}

func (q *sqlRecordingQuerier) QueryStrings(ctx context.Context, sql string, args ...any) ([]string, error) {
	q.record(sql)
	return pipelineStubQuerier{}.QueryStrings(ctx, sql, args...)
}

// capFilling builds a query of exactly the default size cap: head, then as
// many repeats of unit as fit, then tail, padded with spaces.
func capFilling(t *testing.T, head, unit, tail string) string {
	t.Helper()
	n := (schema.DefaultMaxQueryExpressionSizeBytes - len(head) - len(tail)) / len(unit)
	q := head + strings.Repeat(unit, n) + tail
	return q + strings.Repeat(" ", schema.DefaultMaxQueryExpressionSizeBytes-len(q))
}

// capNesting is a query that fills the default size cap with nesting, and
// a shallow query reference Tempo answers the same: parentheses build no
// node, and `true || true` is `true`.
type capNesting struct {
	name          string
	deep, shallow string
}

// capNestings builds, for a query tail (empty for search, a metrics
// pipeline for metrics), the deepest run of parentheses and the tallest `||`
// chain the default size cap admits.
func capNestings(t *testing.T, tail string) []capNesting {
	t.Helper()
	parens := (schema.DefaultMaxQueryExpressionSizeBytes - len("{ }") - len(tail)) / 2
	return []capNesting{
		{
			name:    "run of parentheses",
			deep:    strings.Repeat("(", parens) + "{ }" + strings.Repeat(")", parens) + tail,
			shallow: "{ }" + tail,
		},
		{
			name:    "or chain",
			deep:    capFilling(t, "{ true", " || true", " }"+tail),
			shallow: "{ true }" + tail,
		},
	}
}

// TestCapNestingIsAnswered drives, through every surface that parses a
// client's TraceQL, the queries that fill the default size cap with nesting.
// Each is answered, and asks ClickHouse exactly what its shallow equivalent
// asks, so it answers what reference Tempo answers for both. No query the
// default cap admits reaches the parser's nesting-depth bound.
func TestCapNestingIsAnswered(t *testing.T) {
	t.Parallel()
	for _, ep := range parseSurfaces(t) {
		explain := strings.HasPrefix(ep.name, "explain")
		tail := " | rate()"
		if explain || strings.Contains(ep.name, "Search") || strings.Contains(ep.name, "search") {
			tail = ""
		}
		for _, n := range capNestings(t, tail) {
			t.Run(ep.name+"/"+n.name, func(t *testing.T) {
				t.Parallel()
				if len(n.deep) > schema.DefaultMaxQueryExpressionSizeBytes {
					t.Fatalf("%d bytes, past the default size cap", len(n.deep))
				}
				answer := func(query string) (int, string, []string) {
					q := &sqlRecordingQuerier{}
					status, msg := ep.invoke(t, New(q, schema.DefaultOTelTraces(), "v1.0.0-test", nil), query)
					return status, msg, q.sqls
				}
				status, msg, sqls := answer(n.deep)
				wantStatus, wantMsg, wantSQLs := answer(n.shallow)
				if wantStatus != http.StatusOK {
					t.Fatalf("shallow %q: got %d %q; want it answered", n.shallow, wantStatus, wantMsg)
				}
				if len(wantSQLs) == 0 && !explain {
					t.Fatalf("shallow %q asked ClickHouse nothing", n.shallow)
				}
				if status != wantStatus || msg != wantMsg {
					t.Fatalf("got %d %.200q; want %d %q, as %q answers", status, msg, wantStatus, wantMsg, n.shallow)
				}
				if strings.Join(sqls, "\n") != strings.Join(wantSQLs, "\n") {
					t.Errorf("asked ClickHouse something other than %q does:\n got: %.500v\nwant: %.500v", n.shallow, sqls, wantSQLs)
				}
			})
		}
	}
}

// capChain is a query that fills the default size cap with a chain of one
// operator, a chain the parser's nesting-depth bound admits.
type capChain struct {
	name, query string
}

// capChains builds, for a query tail (empty for search, a metrics pipeline
// for metrics), the tallest chain of each spanset operator and the tallest
// arithmetic chain the default size cap admits.
func capChains(t *testing.T, tail string) []capChain {
	t.Helper()
	var out []capChain
	for _, op := range []string{">>", "<<", ">", "<", "~", "!>>", "&>>", "||", "&&"} {
		out = append(out, capChain{name: op + " chain", query: capFilling(t, "{ }", op+"{ }", tail)})
	}
	return append(out, capChain{name: "arithmetic chain", query: capFilling(t, "{ .a", " + 1", " = 1 }"+tail)})
}

// TestCapChainsAreAnswered drives, through every surface that parses a
// client's TraceQL, the tallest chains the default size cap admits. Each is
// answered, in statements within ClickHouse's max_query_size, where the
// statements of a chain of a few dozen structural operators, a few hundred
// `||` or tens of thousands of arithmetic operations outgrew it.
func TestCapChainsAreAnswered(t *testing.T) {
	t.Parallel()
	for _, ep := range parseSurfaces(t) {
		tail := " | rate()"
		if strings.HasPrefix(ep.name, "explain") || strings.Contains(ep.name, "Search") || strings.Contains(ep.name, "search") {
			tail = ""
		}
		for _, c := range capChains(t, tail) {
			t.Run(ep.name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				if len(c.query) > schema.DefaultMaxQueryExpressionSizeBytes {
					t.Fatalf("%d bytes, past the default size cap", len(c.query))
				}
				q := &sqlRecordingQuerier{}
				status, msg := ep.invoke(t, New(q, schema.DefaultOTelTraces(), "v1.0.0-test", nil), c.query)
				if status != http.StatusOK {
					t.Fatalf("got %d %.300q; want it answered", status, msg)
				}
				for _, sql := range q.sqls {
					if len(sql) > maxQuerySize {
						t.Errorf("asked ClickHouse a statement of %d bytes, past its max_query_size of %d", len(sql), maxQuerySize)
					}
				}
			})
		}
	}
}

// maxQuerySize is ClickHouse's default max_query_size, the longest
// statement it parses.
const maxQuerySize = 256 << 10
