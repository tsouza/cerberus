//go:build chdb

package chclienttest

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/testsql"
)

// labelmap.go — the native label-map scan contract, enforced under chDB.
//
// chDB cannot hand a Map column back through chdb-go's Parquet driver, so
// prepareQuery wraps every Map projection in `toJSONString(...)` and the
// Querier methods JSON-decode it. That round trip erases the column's
// ClickHouse type: `Map(String, Nullable(String))` decodes into a
// `map[string]string` here (a NULL value just becomes ""), while the native
// driver behind *chclient.Client refuses to scan it. checkLabelMaps closes
// that gap by reading the unrewritten query's column types and putting each
// label-map column through [chclient.CheckLabelMapScan], the same contract
// the production scan applies.

// describeColumnName and describeColumnType are the positions of a column's
// name and type in a DESCRIBE result row.
const (
	describeColumnName = 0
	describeColumnType = 1
)

// The positions, counted from zero in projection order, of the columns each
// production decode binds to a label map.
const (
	// sampleLabelsColumn is Attributes in every [chclient.Sample] layout:
	// (MetricName | Line, Attributes, TimeUnix, ...).
	sampleLabelsColumn = 1
	// labelSetColumn is the single Map column of a label-set row.
	labelSetColumn = 0
	// indexVolumeLabelsColumn is the label set of an index-volume row.
	indexVolumeLabelsColumn = 0
	// exemplarAttributesColumn and exemplarExemplarAttributesColumn are the
	// series labels and the exemplar's own attributes of an exemplar row.
	exemplarAttributesColumn         = 1
	exemplarExemplarAttributesColumn = 7
	// detectedFieldAttributesColumn through detectedFieldJSONColumn are the
	// structured metadata, stream labels, logfmt and json extractions of a
	// detected-field row, after its leading line.
	detectedFieldAttributesColumn = 1
	detectedFieldResourceColumn   = 2
	detectedFieldLogfmtColumn     = 3
	detectedFieldJSONColumn       = 4
)

// checkLabelMaps fails when a result column the production decode binds to a
// label map — the columns at positions, counted from zero in projection
// order — carries a ClickHouse type that the native driver cannot scan into
// `map[string]string`. query is the SQL as the handler issued it, before
// prepareQuery's Map rewrite, so DESCRIBE reports the types the native
// protocol would carry.
//
// The check runs whether or not the query returned a row: the type is fixed
// by the query, so a test whose seed yields no rows still fails on a type
// every non-empty answer would be refused for. The caller closes its result
// rows first, so the DESCRIBE reuses the session's connection.
func (c *Client) checkLabelMaps(ctx context.Context, query string, args []any, positions ...int) error {
	cols, err := c.describeResult(ctx, query, args)
	if err != nil {
		return err
	}
	for _, pos := range positions {
		if pos >= len(cols) {
			return fmt.Errorf("chclienttest: label map column %d is past the result's %d columns", pos, len(cols))
		}
		if err := chclient.CheckLabelMapScan(cols[pos].name, cols[pos].chType); err != nil {
			return fmt.Errorf("chclienttest: %w", err)
		}
	}
	return nil
}

// describedColumn is one result column DESCRIBE reports.
type describedColumn struct {
	name, chType string
}

// describedResults caches describeResult's answer across the test binary,
// keyed by describeKey. A chDB-backed suite issues the same handler SQL over
// the same seed many times, and a DESCRIBE costs as much driver round trip
// as the query it describes. Only a Client whose tables all came through
// Seed is cached: its seed text then fixes every table the query reads.
var describedResults sync.Map

// describeKey identifies what a result's column types depend on: the seed
// that created the tables, the SQL with its per-query settings, and the Go
// type of each positional argument (a literal's ClickHouse type follows from
// it). Argument values are left out, so the many windows a suite queries one
// shape over share an entry.
func (c *Client) describeKey(ctx context.Context, query string, args []any) string {
	var b strings.Builder
	b.WriteString(c.seedDDL)
	b.WriteByte(0)
	b.WriteString(withQuerySettings(ctx, query))
	for _, a := range args {
		b.WriteByte(0)
		fmt.Fprintf(&b, "%T", a)
	}
	return b.String()
}

// describeResult returns the name and ClickHouse type of each column query
// projects, in projection order.
func (c *Client) describeResult(ctx context.Context, query string, args []any) ([]describedColumn, error) {
	key := c.describeKey(ctx, query, args)
	cacheable := c.seedDDL != ""
	if cached, ok := describedResults.Load(key); ok && cacheable {
		return cached.([]describedColumn), nil
	}
	rows, err := c.queryContext(ctx, testsql.DescribeResult(query), args...)
	if err != nil {
		return nil, fmt.Errorf("chclienttest: describe result columns: %w", err)
	}
	defer func() { _ = rows.Close() }()
	names, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("chclienttest: describe result columns: %w", err)
	}
	var out []describedColumn
	for rows.Next() {
		cells := make([]string, len(names))
		dest := make([]any, len(cells))
		for i := range cells {
			dest[i] = &cells[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("chclienttest: describe scan: %w", err)
		}
		out = append(out, describedColumn{name: cells[describeColumnName], chType: cells[describeColumnType]})
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		return nil, fmt.Errorf("chclienttest: describe rows.Err: %w", err)
	}
	if cacheable {
		describedResults.Store(key, out)
	}
	return out, nil
}
