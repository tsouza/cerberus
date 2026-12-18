//go:build chdb

package chclienttest

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	_ "github.com/chdb-io/chdb-go/chdb/driver" // registers "chdb" sql driver

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chdbsession"
	"github.com/tsouza/cerberus/internal/testsql"
)

// metadataColumn is the trailing projection alias the Loki log-stream
// path appends to carry per-row structured metadata. It mirrors the
// production rowsCursor's probe constant so this test double binds the
// same five- vs four-destination scan off the result-set column shape.
const metadataColumn = "Metadata"

// histogramLastColumn is the LAST of the nine Histogram*Column aliases a
// chplan.HistogramProjection publishes, mirroring the production
// rowsCursor's own probe constant. A result set ending in it carries the
// histogram-VALUED shape — a bare exp-histogram selector, `sum()` over
// one, or `rate()`/`increase()` over one — and binds thirteen
// destinations instead of four.
//
// Without this branch the harness could not serve ANY histogram-valued
// query: the four-destination scan fails on a thirteen-column result, so
// every chDB-backed handler test was structurally unable to exercise the
// shape (issue #1967).
const histogramLastColumn = "HistogramNegativeBucketCounts"

// histogramColumnCount is the number of columns the histogram projection
// appends after the base four.
const histogramColumnCount = 9

// logLineColumn is the FIRST projection alias a Loki log-stream query
// binds its log line to, and logRowColumns / logRowMetadataColumns are
// the two widths that shape comes in: (Line, Attributes, TimeUnix) and
// the same plus a trailing metadataColumn. They mirror the production
// rowsCursor's probe constants so this double binds the same
// no-numeric-destination scan off the result-set column shape.
//
// A log stream has no numeric value, so the log-row layouts project no
// Value column at all (issue #1430) — matching on the leading alias AND
// the exact width is what keeps the four-wide log+metadata layout from
// being read as the four-wide sample layout.
const logLineColumn = "Line"

const (
	logRowColumns         = 3
	logRowMetadataColumns = 4
)

// sampleColumns is the width of the base metric projection —
// MetricName, Attributes, TimeUnix, Value — that every other metric
// shape appends to. It mirrors the production rowsCursor's own probe
// constant.
const sampleColumns = 4

// mixedDiscriminatorColumn is the trailing projection alias a
// float-vs-histogram `or` appends, and mixedColumns is that shape's
// width. They mirror the production rowsCursor's probe constants (see
// internal/chclient/cursor.go), duplicated here for the same reason
// every other constant in this block is: .go-arch-lint.yml confines
// chclienttest to chclient and testsql, so the alias cannot be imported
// from the chplan package that declares it.
//
// The mixed shape is what a `VectorSetOr` between a float-valued and a
// histogram-valued operand emits. Every row carries all fourteen
// columns — the float arm projects typed zero placeholders rather than
// NULLs — and this trailing UInt8 alone decides whether the row's
// histogram half is meaningful.
//
// Discriminating on the width AND the trailing alias, rather than the
// alias alone, is what keeps this apart from the thirteen-column
// histogram-valued shape: appending the discriminator displaces
// histogramLastColumn from last position, so hasHistogram is false for a
// mixed result and it would otherwise fall to the four-destination
// default scan against fourteen columns.
const (
	mixedDiscriminatorColumn = "_setop_is_histogram"
	mixedColumns             = sampleColumns + histogramColumnCount + 1
)

// Client is a chDB-backed implementation of the Querier interface each
// handler defines (api/prom.Querier, api/loki.Querier, api/tempo.Querier).
// All three are subsets of *chclient.Client's surface, so a single struct
// satisfies them all by method set.
//
// Each Client owns one ephemeral chDB session — empty DSN, temp-dir
// backed — torn down via t.Cleanup when NewChDB returns. Concurrent
// use across goroutines is safe (database/sql is goroutine-safe), but
// tests typically don't need that.
//
// To inject upstream-error behaviour for negative-path tests use
// NewChDBWithError instead — that variant returns the stored error
// from every Querier method without opening a chDB session.
type Client struct {
	db      *sql.DB
	err     error  // when non-nil every Querier method returns this and bypasses db
	seedDDL string // raw DDL accumulated across Seed calls; feeds prepareQuery's star expansion
}

// NewChDB opens an ephemeral chDB session bound to t's lifetime and
// returns a Client that satisfies the prom / loki / tempo Querier
// interfaces. chdb-go shares one catalog across the process (see Seed), so
// when t ends the Client drops every table its Seed calls created before it
// closes the session: a later test in the same process sees none of them,
// whichever tests ran before it.
//
// A test that asserts a rejection followed by a success on the SAME
// session (the guard tests, which raise through throwIf) does not need
// to split that into two sessions. chDB hands results back as Parquet,
// and chdb-go v1.12.0 emits an undecodable page index for the first
// query that SUCCEEDS on a session where an earlier query raised a
// ClickHouse exception; parquet-go v0.30.1 panics inside NewGenericReader
// rather than returning an error (issue #1917). queryContext (see below)
// contains this at the source: it recovers the panic as a plain error
// and, after any query error, flushes the session with a trivial Exec
// that empirically prevents the corruption from reaching the next
// query — proven by TestSessionSurvivesErrorThenSuccess in
// session_recovery_test.go. Opening a fresh session per phase (as
// several existing chdb-tagged tests do) still works and remains
// harmless, just no longer necessary. Real ClickHouse speaks the native
// protocol and has no such coupling, so this binds the chdb lane only.
func NewChDB(t testing.TB) *Client {
	t.Helper()
	// Empty DSN -> chdb-go provisions a temp-dir-backed session that
	// the driver tears down on Close. There is no `:memory:` literal
	// in chdb-go v1.11.0; the temp-dir behaviour is functionally
	// equivalent for unit-test isolation.
	db, err := sql.Open("chdb", "")
	if err != nil {
		t.Fatalf("chclienttest: open chdb: %v", err)
	}
	c := &Client{db: db}
	t.Cleanup(func() {
		for _, table := range testsql.SeedCreatedTables(c.seedDDL) {
			if _, err := db.Exec("DROP TABLE IF EXISTS " + table); err != nil {
				t.Errorf("chclienttest: drop seeded table %s: %v", table, err)
			}
		}
		_ = db.Close()
	})
	if err := db.Ping(); err != nil {
		t.Fatalf("chclienttest: ping chdb: %v", err)
	}
	return c
}

// NewChDBWithError returns a Client whose Querier methods all return
// err. Use it for upstream-error negative-path tests where exercising
// real CH would be cumbersome (e.g. simulating a connection refused).
// The returned Client never opens a chDB session.
func NewChDBWithError(_ *testing.T, err error) *Client {
	if err == nil {
		err = fmt.Errorf("chclienttest: injected error")
	}
	return &Client{err: err}
}

// queryContext is the single choke point every Querier method routes its
// QueryContext call through. It delegates to [chdbsession.SafeQuery], which
// owns the fix for issue #3761 / #1917 (chdb-go's process-wide cached
// session corrupting the Parquet page index of the next successful query
// after a ClickHouse exception) — see that function's doc comment for the
// mechanism. Centralising it in chdbsession rather than duplicating it here
// is what lets every other chdb-tagged caller that opens its own *sql.DB
// (internal/promql's chdbFixture among them) share the same fix.
//
// It is also where the per-query settings stamped on ctx reach the query
// (withQuerySettings), so every Querier method carries them — as
// production's *chclient.Client does for every method through its own
// single queryContext.
func (c *Client) queryContext(ctx context.Context, queryText string, args ...any) (*sql.Rows, error) {
	return chdbsession.SafeQuery(ctx, c.db, withQuerySettings(ctx, queryText), args...)
}

// Seed runs ddl (a multi-statement script of `CREATE …; INSERT …;` etc)
// against the underlying chDB session. The runner splits on top-level
// semicolons so each statement reaches chdb-go's single-statement
// Exec individually. Empty statements are skipped. Any failure fails
// the test fatally — seeding is a test-setup concern, not an
// assertable behaviour.
//
// Cross-test isolation: chdb-go shares one engine across a process, so
// CREATE TABLE statements from a prior test would collide with this
// one's seed (chdb-go v1.11.0 has no `:memory:` flavour that resets
// per-Open — every connection lands in the same shared catalog). NewChDB
// drops the tables a Client's seeds created when its test ends, and the
// seed-applier also promotes bare `CREATE TABLE` to `CREATE OR REPLACE
// TABLE` so each test's setup is idempotent against a table created
// outside Seed. Authors who want the upstream semantics
// can opt out by writing `CREATE OR REPLACE TABLE` / `CREATE TABLE IF
// NOT EXISTS` themselves — the rewrite only fires on the bare form.
func (c *Client) Seed(t testing.TB, ddl string) {
	t.Helper()
	if c.db == nil {
		t.Fatalf("chclienttest: Seed called on error-only client")
	}
	c.seedDDL += ddl + "\n"
	for _, stmt := range testsql.BackfillMetricsColumns(testsql.SplitStatements(ddl)) {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		stmt = testsql.PromoteCreateTable(stmt)
		if _, err := c.db.Exec(stmt); err != nil {
			t.Fatalf("chclienttest: seed exec failed:\n--- stmt ---\n%s\n--- err ---\n%v", stmt, err)
		}
	}
}

// prepareQuery runs the SAME four-pass rewrite pipeline test/spec's
// round-trip runner and perf profiler use (see internal/testsql's doc
// comment: "there is exactly one rewrite pipeline, consumed twice
// there and a third time by the handler-level chDB fake in
// internal/chclienttest") — [testsql.ExpandStarProjection] so a
// hoisted `SELECT * FROM (<named-projection subquery>)` exposes its
// Map columns by name, [testsql.RewriteMapProjections] to wrap them in
// `toJSONString(...)`, then [testsql.NestMapOrderBy] and
// [testsql.NestMapWhere] to push an outer ORDER BY or WHERE that still
// references the now-wrapped Map column (bare, subscripted, or passed
// to a function like `mapSort(...)` / `mapConcat(...)`) one level below
// the wrap, back onto the still-raw Map.
//
// Every Querier method routes its SQL through this single choke point
// rather than calling testsql.RewriteMapProjections alone: skipping the
// other passes left real gaps — the route-A streaming-matrix ordering
// hook (engine.rangeSeriesOrderer / prom.lang.RangeSeriesOrder) emits
// `SELECT * FROM (<sub>) ORDER BY mapSort(Attributes), TimeUnix`, which
// RewriteMapProjections alone cannot rewrite (its own
// `SELECT * FROM (<subquery>)` fast path requires an exact match with
// nothing trailing the closing paren, so a trailing ORDER BY falls
// through to the generic path, which sees a literal `*` projection and
// never learns the Map column's name to wrap) — so the Map column
// reached chdb-go's parquet driver raw, surfacing as "could not cast to
// type: MAP" or "converting NULL to string is unsupported" depending on
// row shape, not as a genuine handler regression. A `limit_ratio`
// predicate fused directly atop the final projection is the same gap
// for a trailing WHERE instead of ORDER BY — see [testsql.NestMapWhere].
func (c *Client) prepareQuery(query string) string {
	mapColumns := testsql.SeedMapColumns(c.seedDDL)
	query = testsql.ExpandStarProjection(query, testsql.SeedTableColumns(c.seedDDL))
	query = testsql.RewriteMapProjectionsWithMapColumns(query, mapColumns)
	query = testsql.NestMapOrderBy(query, mapColumns...)
	query = testsql.NestMapWhere(query, mapColumns...)
	return query
}

// Query satisfies the *chclient.Client.Query surface — it runs sql
// with positional args and decodes each row into a chclient.Sample.
// The SQL must project (MetricName, Attributes, TimeUnix, Value) in
// that order, or the Loki log-stream shape (Line, Attributes,
// TimeUnix[, Metadata]), which carries no Value column; the Attributes
// column is rewritten to toJSONString(…) before the round-trip and
// JSON-decoded back to a map[string]string on the Go side, and its
// ClickHouse type is held to the native label-map scan contract (see
// checkLabelMaps).
func (c *Client) Query(ctx context.Context, query string, args ...any) ([]chclient.Sample, error) {
	if c.err != nil {
		return nil, c.err
	}
	rewritten := c.prepareQuery(query)
	rows, err := c.queryContext(ctx, rewritten, args...)
	if err != nil {
		return nil, fmt.Errorf("chclienttest: query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	// Mirror the production rowsCursor shape probe: the Loki log-stream
	// projection leads with `Line` and carries no Value column, optionally
	// appending a trailing `Metadata` column (a `toJSONString(<Map>)`
	// JSON-object String); every metric path projects the base four. Bind
	// the scan to the column shape so the four-column metric / prom /
	// tempo paths stay a four-destination scan and the log-stream path
	// binds no float.
	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("chclienttest: columns: %w", err)
	}
	hasMetadata := len(cols) > 0 && cols[len(cols)-1] == metadataColumn
	hasHistogram := len(cols) == sampleColumns+histogramColumnCount &&
		cols[len(cols)-1] == histogramLastColumn
	isMixed := len(cols) == mixedColumns && cols[len(cols)-1] == mixedDiscriminatorColumn
	// The log-row layouts bind no numeric destination at all. Recognise
	// them by the leading alias plus the exact width, exactly as the
	// production probeRowShape does, so the four-wide log+metadata layout
	// is never mistaken for the four-wide sample layout. Structured
	// metadata rides only on a log row — no head projects a metric result
	// with metadata attached.
	isLogRow := len(cols) == logRowColumns && cols[0] == logLineColumn
	isLogRowMetadata := len(cols) == logRowMetadataColumns && cols[0] == logLineColumn && hasMetadata

	var out []chclient.Sample
	for rows.Next() {
		var (
			name         string
			attrsJSON    string
			ts           time.Time
			value        float64
			metadataJSON string
			hv           *chclient.HistogramValue
		)
		switch {
		case hasHistogram:
			// The nine histogram columns scan into `any` rather than
			// typed destinations: chdb-go's Parquet driver hands back
			// its own native Go values (int64 / float64 / []any) and
			// does not implement the typed conversions clickhouse-go
			// does, so the harness normalises them itself. Production
			// binds concrete types against the emitter's pinned CH
			// types instead — see internal/chclient/cursor.go.
			cells, err := scanHistogramCells(rows, []any{&name, &attrsJSON, (*chclient.SampleTime)(&ts), &value})
			if err != nil {
				return nil, err
			}
			decoded, err := histogramFromCells(cells)
			if err != nil {
				return nil, err
			}
			hv = decoded
		case isMixed:
			// The mixed shape carries the float destinations AND the
			// nine histogram cells on every row; the trailing
			// discriminator says which half this row means. Reuse the
			// same cells/histogramFromCells normalisation the
			// histogram-valued arm uses, for the same chdb-go
			// Parquet-driver reason, and read the discriminator through
			// it too — chDB hands a UInt8 back as its own native
			// integer type rather than a Go bool.
			var discriminator any
			cells, err := scanHistogramCells(rows, []any{&name, &attrsJSON, (*chclient.SampleTime)(&ts), &value}, &discriminator)
			if err != nil {
				return nil, err
			}
			isHistogramRow, err := cellFloat(discriminator, mixedDiscriminatorColumn)
			if err != nil {
				return nil, fmt.Errorf("chclienttest: mixed discriminator: %w", err)
			}
			if isHistogramRow != 0 {
				decoded, err := histogramFromCells(cells)
				if err != nil {
					return nil, err
				}
				hv = decoded
			}
		// The log-row arms come BEFORE hasMetadata: a log+metadata result
		// satisfies both predicates, and only the log-row arm binds the
		// correct destination count (no float).
		case isLogRow:
			if err := rows.Scan(&name, &attrsJSON, &ts); err != nil {
				return nil, fmt.Errorf("chclienttest: scan: %w", err)
			}
		case isLogRowMetadata:
			if err := rows.Scan(&name, &attrsJSON, &ts, &metadataJSON); err != nil {
				return nil, fmt.Errorf("chclienttest: scan: %w", err)
			}
		default:
			if err := rows.Scan(&name, &attrsJSON, (*chclient.SampleTime)(&ts), &value); err != nil {
				return nil, fmt.Errorf("chclienttest: scan: %w", err)
			}
		}
		labels, err := decodeMapJSON(attrsJSON)
		if err != nil {
			return nil, err
		}
		metadata, err := decodeMapJSON(metadataJSON)
		if err != nil {
			return nil, err
		}
		out = append(out, chclient.Sample{
			MetricName: name,
			Labels:     labels,
			Timestamp:  ts,
			Value:      value,
			Metadata:   metadata,
			Histogram:  hv,
		})
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		return nil, fmt.Errorf("chclienttest: rows.Err: %w", err)
	}
	_ = rows.Close()
	if err := c.checkLabelMaps(ctx, query, args, sampleLabelsColumn); err != nil {
		return nil, err
	}
	return out, nil
}

// QueryCursor returns a streaming chclient.Cursor over the result
// set. Internally this drains the underlying database/sql rows into a
// slice and returns a slice-backed cursor — chdb-go does not surface
// the same Rows lifetime guarantees clickhouse-go does, and handler
// tests don't exercise the streaming-memory contract anyway (the
// allocation benchmark lives in a separate fixture).
func (c *Client) QueryCursor(ctx context.Context, query string, args ...any) (chclient.Cursor, error) {
	if c.err != nil {
		return nil, c.err
	}
	samples, err := c.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return newSliceCursor(samples), nil
}

// QueryStrings runs sql and decodes a single-string-column result.
// No Map column is involved so the SQL is passed through verbatim.
func (c *Client) QueryStrings(ctx context.Context, query string, args ...any) ([]string, error) {
	if c.err != nil {
		return nil, c.err
	}
	rows, err := c.queryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("chclienttest: query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("chclienttest: scan: %w", err)
		}
		out = append(out, s)
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		return nil, fmt.Errorf("chclienttest: rows.Err: %w", err)
	}
	return out, nil
}

// QueryNameTypePairs runs sql and decodes a two-string-column result into
// chclient.NameTypePair tuples, the shape the boot requirements check reads
// system.columns and system.tables through.
func (c *Client) QueryNameTypePairs(ctx context.Context, query string, args ...any) ([]chclient.NameTypePair, error) {
	if c.err != nil {
		return nil, c.err
	}
	rows, err := c.queryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("chclienttest: query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []chclient.NameTypePair
	for rows.Next() {
		var p chclient.NameTypePair
		if err := rows.Scan(&p.Name, &p.Type); err != nil {
			return nil, fmt.Errorf("chclienttest: scan: %w", err)
		}
		out = append(out, p)
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		return nil, fmt.Errorf("chclienttest: rows.Err: %w", err)
	}
	return out, nil
}

// QueryDetectedFieldRows runs sql and decodes a (String, Map, Map, Map,
// Map) five-column result set into chclient.DetectedFieldRow tuples.
// Used by /loki/api/v1/detected_fields and
// /loki/api/v1/detected_field/{name}/values: the line, its structured
// metadata, its stream labels, and the `| logfmt` / `| json`
// parser-stage extractions ClickHouse evaluated for it. The four Map
// columns are wrapped server-side in toJSONString(...) by
// rewriteMapProjections and decoded back on the Go side per the chDB
// driver Map-panic probe.
func (c *Client) QueryDetectedFieldRows(ctx context.Context, query string, args ...any) ([]chclient.DetectedFieldRow, error) {
	if c.err != nil {
		return nil, c.err
	}
	rewritten := c.prepareQuery(query)
	rows, err := c.queryContext(ctx, rewritten, args...)
	if err != nil {
		return nil, fmt.Errorf("chclienttest: query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []chclient.DetectedFieldRow
	for rows.Next() {
		var (
			line         string
			attrsJSON    string
			resourceJSON string
			logfmtJSON   string
			jsonJSON     string
		)
		if err := rows.Scan(&line, &attrsJSON, &resourceJSON, &logfmtJSON, &jsonJSON); err != nil {
			return nil, fmt.Errorf("chclienttest: scan: %w", err)
		}
		attrs, err := decodeMapJSON(attrsJSON)
		if err != nil {
			return nil, err
		}
		resource, err := decodeMapJSON(resourceJSON)
		if err != nil {
			return nil, err
		}
		logfmtFields, err := decodeMapJSON(logfmtJSON)
		if err != nil {
			return nil, err
		}
		jsonFields, err := decodeMapJSON(jsonJSON)
		if err != nil {
			return nil, err
		}
		out = append(out, chclient.DetectedFieldRow{
			Line:         line,
			Attributes:   attrs,
			Resource:     resource,
			LogfmtFields: logfmtFields,
			JSONFields:   jsonFields,
		})
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		return nil, fmt.Errorf("chclienttest: rows.Err: %w", err)
	}
	_ = rows.Close()
	if err := c.checkLabelMaps(ctx, query, args,
		detectedFieldAttributesColumn, detectedFieldResourceColumn,
		detectedFieldLogfmtColumn, detectedFieldJSONColumn); err != nil {
		return nil, err
	}
	return out, nil
}

// QueryTimestampedLines runs sql and decodes a (DateTime64, String,
// String) three-column result set into chclient.TimestampedLine tuples.
// Used by /loki/api/v1/patterns to feed the drain template miner.
func (c *Client) QueryTimestampedLines(ctx context.Context, query string, args ...any) ([]chclient.TimestampedLine, error) {
	if c.err != nil {
		return nil, c.err
	}
	rows, err := c.queryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("chclienttest: query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []chclient.TimestampedLine
	for rows.Next() {
		var (
			ts       time.Time
			body     string
			severity string
		)
		if err := rows.Scan(&ts, &body, &severity); err != nil {
			return nil, fmt.Errorf("chclienttest: scan: %w", err)
		}
		out = append(out, chclient.TimestampedLine{Timestamp: ts, Body: body, Severity: severity})
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		return nil, fmt.Errorf("chclienttest: rows.Err: %w", err)
	}
	return out, nil
}

// QueryExemplars runs sql expecting the 8-column shape EmitQueryExemplars
// projects (MetricName, Attributes, ServiceName, Timestamp, Value,
// TraceID, SpanID, ExemplarAttributes). Used by /api/v1/query_exemplars.
// Map(String,String) columns are wrapped server-side in toJSONString(...)
// by rewriteMapProjections and decoded back on the Go side per the chDB
// driver Map-panic probe.
func (c *Client) QueryExemplars(ctx context.Context, query string, args ...any) ([]chclient.ExemplarRow, error) {
	if c.err != nil {
		return nil, c.err
	}
	rewritten := c.prepareQuery(query)
	rows, err := c.queryContext(ctx, rewritten, args...)
	if err != nil {
		return nil, fmt.Errorf("chclienttest: query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []chclient.ExemplarRow
	for rows.Next() {
		var (
			r           chclient.ExemplarRow
			attrsJSON   string
			exAttrsJSON string
		)
		if err := rows.Scan(
			&r.MetricName,
			&attrsJSON,
			&r.ServiceName,
			&r.Timestamp,
			&r.Value,
			&r.TraceID,
			&r.SpanID,
			&exAttrsJSON,
		); err != nil {
			return nil, fmt.Errorf("chclienttest: scan: %w", err)
		}
		attrs, err := decodeMapJSON(attrsJSON)
		if err != nil {
			return nil, err
		}
		exAttrs, err := decodeMapJSON(exAttrsJSON)
		if err != nil {
			return nil, err
		}
		r.Attributes = attrs
		r.ExemplarAttributes = exAttrs
		out = append(out, r)
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		return nil, fmt.Errorf("chclienttest: rows.Err: %w", err)
	}
	_ = rows.Close()
	if err := c.checkLabelMaps(ctx, query, args, exemplarAttributesColumn, exemplarExemplarAttributesColumn); err != nil {
		return nil, err
	}
	return out, nil
}

// QueryLabelSets runs sql expecting a single Map(String,String) column
// per row. The column is rewritten to toJSONString(…) and decoded back
// on the Go side.
func (c *Client) QueryLabelSets(ctx context.Context, query string, args ...any) ([]map[string]string, error) {
	if c.err != nil {
		return nil, c.err
	}
	rewritten := c.prepareQuery(query)
	rows, err := c.queryContext(ctx, rewritten, args...)
	if err != nil {
		return nil, fmt.Errorf("chclienttest: query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []map[string]string
	for rows.Next() {
		var attrsJSON string
		if err := rows.Scan(&attrsJSON); err != nil {
			return nil, fmt.Errorf("chclienttest: scan: %w", err)
		}
		labels, err := decodeMapJSON(attrsJSON)
		if err != nil {
			return nil, err
		}
		out = append(out, labels)
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		return nil, fmt.Errorf("chclienttest: rows.Err: %w", err)
	}
	_ = rows.Close()
	if err := c.checkLabelMaps(ctx, query, args, labelSetColumn); err != nil {
		return nil, err
	}
	return out, nil
}

// QueryLabelCardinalities runs sql expecting a (LabelKey, cardinality)
// string/uint64 pair per row — the loki label-catalog read path (cerberus
// issue #2770).
func (c *Client) QueryLabelCardinalities(ctx context.Context, query string, args ...any) ([]chclient.LabelCardinalityRow, error) {
	if c.err != nil {
		return nil, c.err
	}
	rows, err := c.queryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("chclienttest: query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []chclient.LabelCardinalityRow
	for rows.Next() {
		var r chclient.LabelCardinalityRow
		if err := rows.Scan(&r.LabelKey, &r.Cardinality); err != nil {
			return nil, fmt.Errorf("chclienttest: scan: %w", err)
		}
		out = append(out, r)
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		return nil, fmt.Errorf("chclienttest: rows.Err: %w", err)
	}
	return out, nil
}

// QueryMetricMeta runs sql expecting (name, description, unit) string
// triples per row. metricType is stamped onto every returned row, the
// same convention chclient.Client.QueryMetricMeta uses (the metric
// type is a property of the table the row came from, not the row).
func (c *Client) QueryMetricMeta(
	ctx context.Context, query, metricType string, args ...any,
) ([]chclient.MetricMetaRow, error) {
	if c.err != nil {
		return nil, c.err
	}
	rows, err := c.queryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("chclienttest: query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []chclient.MetricMetaRow
	for rows.Next() {
		var r chclient.MetricMetaRow
		r.Type = metricType
		if err := rows.Scan(&r.Name, &r.Description, &r.Unit); err != nil {
			return nil, fmt.Errorf("chclienttest: scan: %w", err)
		}
		out = append(out, r)
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		return nil, fmt.Errorf("chclienttest: rows.Err: %w", err)
	}
	return out, nil
}

// QueryIndexStats runs sql expecting one (streams, entries, bytes) row.
// Loki /index/stats consumes this; the prom head doesn't but the
// signature is here so a single Client covers all three handlers.
func (c *Client) QueryIndexStats(ctx context.Context, query string, args ...any) (chclient.IndexStatsRow, error) {
	if c.err != nil {
		return chclient.IndexStatsRow{}, c.err
	}
	rows, err := c.queryContext(ctx, query, args...)
	if err != nil {
		return chclient.IndexStatsRow{}, fmt.Errorf("chclienttest: query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out chclient.IndexStatsRow
	if rows.Next() {
		if err := rows.Scan(&out.Streams, &out.Entries, &out.Bytes); err != nil {
			return chclient.IndexStatsRow{}, fmt.Errorf("chclienttest: scan: %w", err)
		}
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		return chclient.IndexStatsRow{}, fmt.Errorf("chclienttest: rows.Err: %w", err)
	}
	return out, nil
}

// QueryIndexVolume runs sql expecting (Map(String,String), UInt64)
// rows. Same Map-column rewrite as QueryLabelSets.
func (c *Client) QueryIndexVolume(ctx context.Context, query string, args ...any) ([]chclient.IndexVolumeRow, error) {
	if c.err != nil {
		return nil, c.err
	}
	rewritten := c.prepareQuery(query)
	rows, err := c.queryContext(ctx, rewritten, args...)
	if err != nil {
		return nil, fmt.Errorf("chclienttest: query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []chclient.IndexVolumeRow
	for rows.Next() {
		var (
			attrsJSON string
			bytes     uint64
		)
		if err := rows.Scan(&attrsJSON, &bytes); err != nil {
			return nil, fmt.Errorf("chclienttest: scan: %w", err)
		}
		labels, err := decodeMapJSON(attrsJSON)
		if err != nil {
			return nil, err
		}
		out = append(out, chclient.IndexVolumeRow{Labels: labels, Bytes: bytes})
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		return nil, fmt.Errorf("chclienttest: rows.Err: %w", err)
	}
	_ = rows.Close()
	if err := c.checkLabelMaps(ctx, query, args, indexVolumeLabelsColumn); err != nil {
		return nil, err
	}
	return out, nil
}

// withQuerySettings appends a `SETTINGS k=v, …` clause for any per-query
// ClickHouse settings the engine stamped onto ctx via
// chclient.WithQuerySetting — most notably
// allow_experimental_time_series_aggregate_functions=1, which the engine
// attaches whenever the optimized plan carries a chplan.RangeWindowGridNative
// node (the native timeSeriesRateToGrid family).
//
// Production's *chclient.Client applies these through the clickhouse-go
// protocol settings map; the chdb-go database/sql driver has no protocol
// settings hook, so the faithful equivalent is the SQL-level SETTINGS
// clause chDB honours identically. Without it a native-rate plan fails in
// chDB with "Aggregate function timeSeriesRateToGrid is experimental and
// disabled by default" (UNKNOWN_AGGREGATE_FUNCTION) — the exact gate
// production satisfies via the protocol setting. The clause is a no-op for
// every query that carries no stamped setting (the common case), so the
// non-native paths are byte-unchanged.
//
// A string-valued setting (`session_timezone`, for instance) renders as a
// quoted string literal, the form the SETTINGS clause requires for it;
// every other value renders through %v.
func withQuerySettings(ctx context.Context, sql string) string {
	settings := chclient.QuerySettingsFromContext(ctx)
	if len(settings) == 0 {
		return sql
	}
	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(sql)
	b.WriteString(" SETTINGS ")
	for i, k := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(k)
		b.WriteByte('=')
		if s, ok := settings[k].(string); ok {
			b.WriteString(settingStringLiteral(s))
			continue
		}
		fmt.Fprintf(&b, "%v", settings[k])
	}
	return b.String()
}

// settingStringLiteral quotes s as a ClickHouse string literal: single
// quotes, with backslash and single quote backslash-escaped.
func settingStringLiteral(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

// decodeMapJSON unmarshals the toJSONString(…) output. An empty
// payload (Map() literal) decodes to nil to match clickhouse-go's
// behaviour on an empty Map.
func decodeMapJSON(s string) (map[string]string, error) {
	if s == "" || s == "{}" {
		return nil, nil
	}
	out := map[string]string{}
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, fmt.Errorf("chclienttest: decode map %q: %w", s, err)
	}
	return out, nil
}

// histogramFromCells normalises the nine driver-native histogram cells
// into a chclient.HistogramValue, in the positional order
// chplan.HistogramProjection publishes them: Count, Sum, Scale,
// ZeroThreshold, ZeroCount, PositiveOffset, PositiveBucketCounts,
// NegativeOffset, NegativeBucketCounts.
func histogramFromCells(cells []any) (*chclient.HistogramValue, error) {
	if len(cells) != histogramColumnCount {
		return nil, fmt.Errorf("chclienttest: histogram row has %d cells, want %d", len(cells), histogramColumnCount)
	}
	count, err := cellFloat(cells[0], "HistogramCount")
	if err != nil {
		return nil, err
	}
	sum, err := cellFloat(cells[1], "HistogramSum")
	if err != nil {
		return nil, err
	}
	scale, err := cellInt32(cells[2], "HistogramScale")
	if err != nil {
		return nil, err
	}
	zeroThreshold, err := cellFloat(cells[3], "HistogramZeroThreshold")
	if err != nil {
		return nil, err
	}
	zeroCount, err := cellFloat(cells[4], "HistogramZeroCount")
	if err != nil {
		return nil, err
	}
	posOffset, err := cellInt32(cells[5], "HistogramPositiveOffset")
	if err != nil {
		return nil, err
	}
	posBuckets, err := cellFloats(cells[6], "HistogramPositiveBucketCounts")
	if err != nil {
		return nil, err
	}
	negOffset, err := cellInt32(cells[7], "HistogramNegativeOffset")
	if err != nil {
		return nil, err
	}
	negBuckets, err := cellFloats(cells[8], "HistogramNegativeBucketCounts")
	if err != nil {
		return nil, err
	}
	return &chclient.HistogramValue{
		Count:                count,
		Sum:                  sum,
		Scale:                scale,
		ZeroThreshold:        zeroThreshold,
		ZeroCount:            zeroCount,
		PositiveOffset:       posOffset,
		PositiveBucketCounts: posBuckets,
		NegativeOffset:       negOffset,
		NegativeBucketCounts: negBuckets,
	}, nil
}

// scanHistogramCells scans one row of the histogram-valued or mixed
// layout: the sample destinations, then the nine histogram cells into
// `any`, then any trailing destinations. It holds the cells to the
// types the production scan binds ([requireHistogramCellTypes]) before
// returning them.
func scanHistogramCells(rows *sql.Rows, sample []any, trailing ...any) ([]any, error) {
	cells := make([]any, histogramColumnCount)
	dest := make([]any, 0, len(sample)+len(cells)+len(trailing))
	dest = append(dest, sample...)
	for i := range cells {
		dest = append(dest, &cells[i])
	}
	dest = append(dest, trailing...)
	if err := rows.Scan(dest...); err != nil {
		return nil, fmt.Errorf("chclienttest: scan: %w", err)
	}
	if err := requireHistogramCellTypes(cells); err != nil {
		return nil, err
	}
	return cells, nil
}

// requireHistogramCellTypes fails a row whose histogram cells do not carry
// the ClickHouse types the production scanner binds: Float64 for the counts,
// the sum and the zero threshold, Int32 for the scale and the two bucket
// offsets ([chplan.HistogramProjection]'s pinned output contract). The
// production scanner binds one typed destination per column and rejects a
// mismatch on every row, whichever sample kind the row carries; chdb-go hands
// each cell back at its column's own Go width, so the same mismatch is
// visible here before [histogramFromCells] normalises the values. A mixed
// row's histogram cells are checked whether or not its discriminator marks
// it a histogram. The two bucket arrays are not checked: chdb-go hands an
// array back as its text rendering or as []any, which carries no element
// type.
func requireHistogramCellTypes(cells []any) error {
	if len(cells) != histogramColumnCount {
		return fmt.Errorf("chclienttest: histogram row has %d cells, want %d", len(cells), histogramColumnCount)
	}
	for i, column := range histogramCellColumns {
		var ok bool
		switch i {
		case histogramScaleCell, histogramPositiveOffsetCell, histogramNegativeOffsetCell:
			_, ok = cells[i].(int32)
		case histogramPositiveBucketsCell, histogramNegativeBucketsCell:
			ok = true
		default:
			_, ok = cells[i].(float64)
		}
		if !ok {
			return fmt.Errorf("chclienttest: %s is %T, which the response scanner does not read", column, cells[i])
		}
	}
	return nil
}

// histogramCellColumns names the nine histogram cells in the positional
// order [histogramFromCells] reads them.
var histogramCellColumns = [histogramColumnCount]string{
	"HistogramCount", "HistogramSum", "HistogramScale", "HistogramZeroThreshold", "HistogramZeroCount",
	"HistogramPositiveOffset", "HistogramPositiveBucketCounts", "HistogramNegativeOffset", "HistogramNegativeBucketCounts",
}

// The positions in [histogramCellColumns] of the cells that are not Float64.
const (
	histogramScaleCell           = 2
	histogramPositiveOffsetCell  = 5
	histogramPositiveBucketsCell = 6
	histogramNegativeOffsetCell  = 7
	histogramNegativeBucketsCell = 8
)

// cellFloat coerces one driver-native numeric cell to float64.
//
// chdb-go's Parquet driver hands a numeric column back at the Go width
// matching the ClickHouse type rather than normalising everything to
// int64 / float64, so every integer width is accepted: the mixed
// set-op's `_setop_is_histogram` discriminator is a UInt8 and arrives as
// a Go uint8, while the count/sum slots the emitter pins to Float64
// arrive as float64.
func cellFloat(v any, column string) (float64, error) {
	switch n := v.(type) {
	case nil:
		return 0, nil
	case float64:
		return n, nil
	case float32:
		return float64(n), nil
	case int:
		return float64(n), nil
	case int64:
		return float64(n), nil
	case int32:
		return float64(n), nil
	case int16:
		return float64(n), nil
	case int8:
		return float64(n), nil
	case uint:
		return float64(n), nil
	case uint64:
		return float64(n), nil
	case uint32:
		return float64(n), nil
	case uint16:
		return float64(n), nil
	case uint8:
		return float64(n), nil
	}
	return 0, fmt.Errorf("chclienttest: %s is %T, want a number", column, v)
}

// cellInt32 coerces one driver-native numeric cell to int32 — the width
// the emitter pins Scale and the two bucket offsets to.
func cellInt32(v any, column string) (int32, error) {
	f, err := cellFloat(v, column)
	if err != nil {
		return 0, err
	}
	return int32(f), nil
}

// cellFloats coerces one driver-native array cell to []float64.
//
// chdb-go's Parquet driver does not surface an Array column as a Go
// slice: it hands back ClickHouse's own text rendering of the array
// ("[1,2,3]"), as a string or []byte. That form is valid JSON for a
// numeric array, so it decodes directly. The []any / []float64 cases
// cover a driver that does return a slice, so this helper does not have
// to change if chdb-go starts doing so.
func cellFloats(v any, column string) ([]float64, error) {
	switch arr := v.(type) {
	case nil:
		return nil, nil
	case []float64:
		return arr, nil
	case []any:
		out := make([]float64, 0, len(arr))
		for i, e := range arr {
			f, err := cellFloat(e, fmt.Sprintf("%s[%d]", column, i))
			if err != nil {
				return nil, err
			}
			out = append(out, f)
		}
		return out, nil
	case string:
		return parseArrayLiteral(arr, column)
	case []byte:
		return parseArrayLiteral(string(arr), column)
	}
	return nil, fmt.Errorf("chclienttest: %s is %T, want an array", column, v)
}

// parseArrayLiteral decodes ClickHouse's text rendering of a numeric
// array. An empty CH array renders "[]", which decodes to an empty
// non-nil slice; every consumer reads these ladders through len(), so
// empty and nil are interchangeable here.
func parseArrayLiteral(s, column string) ([]float64, error) {
	var out []float64
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, fmt.Errorf("chclienttest: %s is %q, which is not a numeric array: %w", column, s, err)
	}
	return out, nil
}
