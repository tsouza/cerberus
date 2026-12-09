package chclient

import (
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/column"
)

// label_map_scan.go — the label-map scan contract, as a callable check.
//
// Every row-path decode in this package binds a ClickHouse Map column to a
// `map[string]string` destination ([Sample.Labels], [ExemplarRow.Attributes],
// [DetectedFieldRow] and the label-set / index-volume scans). Whether that
// scan succeeds is decided by clickhouse-go's column type, not by the row's
// values: `Map(String, Nullable(String))` scans into `map[string]*string`
// and is rejected for `map[string]string` even on a row with no NULL in it.
//
// [CheckLabelMapScan] asks the driver itself, so a caller that never talks
// the native protocol — the chDB-backed test client — enforces the same
// contract without restating which types qualify.

// labelMapScanTimezone is the location handed to the driver's column
// constructor. It decides only how a DateTime column would render, which
// cannot change whether a column scans into a map.
var labelMapScanTimezone = time.UTC

// CheckLabelMapScan returns the error the native driver raises when the
// result column name, of ClickHouse type chType, is scanned into the
// `map[string]string` destination this package binds a label map to, or nil
// when that scan is supported. The error is the driver's own, wrapped as its
// row scan wraps it, so it reads `clickhouse [ScanRow]: (<name>) converting
// <chType> to *map[string]string is unsupported…`.
func CheckLabelMapScan(name, chType string) error {
	col, err := column.Type(chType).Column(name, &column.ServerContext{Timezone: labelMapScanTimezone})
	if err != nil {
		return fmt.Errorf("chclient: label map (%s) of type %s: %w", name, chType, err)
	}
	// One empty row is enough: the driver accepts or rejects the
	// destination by the column's scan type, before it reads a value.
	if err := col.AppendRow(nil); err != nil {
		return fmt.Errorf("chclient: label map (%s) of type %s: %w", name, chType, err)
	}
	var dest map[string]string
	if err := col.ScanRow(&dest, 0); err != nil {
		return fmt.Errorf("chclient: scan: %w", &clickhouse.OpError{Err: err, ColumnName: name})
	}
	return nil
}
