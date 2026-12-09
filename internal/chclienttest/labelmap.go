//go:build chdb

package chclienttest

import (
	"context"
	"fmt"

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
// The native driver rejects the type only when it scans a row, so the check
// runs only for a result that returned one: an empty result decodes on both
// paths. The caller closes its result rows first, so the DESCRIBE reuses the
// session's connection.
func (c *Client) checkLabelMaps(ctx context.Context, sawRow bool, query string, args []any, positions ...int) error {
	if !sawRow {
		return nil
	}
	rows, err := c.queryContext(ctx, testsql.DescribeResult(query), args...)
	if err != nil {
		return fmt.Errorf("chclienttest: describe result columns: %w", err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return fmt.Errorf("chclienttest: describe result columns: %w", err)
	}
	var names, types []string
	for rows.Next() {
		cells := make([]string, len(cols))
		dest := make([]any, len(cells))
		for i := range cells {
			dest[i] = &cells[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return fmt.Errorf("chclienttest: describe scan: %w", err)
		}
		names = append(names, cells[describeColumnName])
		types = append(types, cells[describeColumnType])
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		return fmt.Errorf("chclienttest: describe rows.Err: %w", err)
	}
	for _, pos := range positions {
		if pos >= len(types) {
			return fmt.Errorf("chclienttest: label map column %d is past the result's %d columns", pos, len(types))
		}
		if err := chclient.CheckLabelMapScan(names[pos], types[pos]); err != nil {
			return fmt.Errorf("chclienttest: %w", err)
		}
	}
	return nil
}
