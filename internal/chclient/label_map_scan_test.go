package chclient

import (
	"errors"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/column"
)

// TestCheckLabelMapScan pins which ClickHouse column types the row path can
// bind to its `map[string]string` label destination. The rejections carry the
// driver's own converter error, naming the column's type, so a caller that
// surfaces it reports the same failure the native scan does.
func TestCheckLabelMapScan(t *testing.T) {
	t.Parallel()
	accepted := []string{
		"Map(String, String)",
		"Map(LowCardinality(String), String)",
		"Map(LowCardinality(String), LowCardinality(String))",
	}
	for _, chType := range accepted {
		if err := CheckLabelMapScan("Attributes", chType); err != nil {
			t.Errorf("CheckLabelMapScan(%q) = %v, want nil", chType, err)
		}
	}
	rejected := []string{
		"Map(String, Nullable(String))",
		"Map(String, LowCardinality(Nullable(String)))",
		"Map(String, Float64)",
		"Map(String, Array(String))",
		"String",
	}
	for _, chType := range rejected {
		err := CheckLabelMapScan("Attributes", chType)
		if err == nil {
			t.Errorf("CheckLabelMapScan(%q) = nil, want a scan error", chType)
			continue
		}
		if !strings.Contains(err.Error(), chType) {
			t.Errorf("CheckLabelMapScan(%q) = %q, want the error to name the type", chType, err)
		}
		if !strings.Contains(err.Error(), "(Attributes)") {
			t.Errorf("CheckLabelMapScan(%q) = %q, want the error to name the column", chType, err)
		}
	}
}

// TestCheckLabelMapScanNullableIsTheDriverError pins the Nullable-valued
// rejection to the driver's converter error, the one the native scan of a
// `Map(String, Nullable(String))` label map returns.
func TestCheckLabelMapScanNullableIsTheDriverError(t *testing.T) {
	t.Parallel()
	const chType = "Map(String, Nullable(String))"
	err := CheckLabelMapScan("Attributes", chType)
	var conv *column.ColumnConverterError
	if !errors.As(err, &conv) {
		t.Fatalf("CheckLabelMapScan(%q) = %v, want a *column.ColumnConverterError", chType, err)
	}
	if conv.Op != "ScanRow" || conv.From != chType || conv.To != "*map[string]string" {
		t.Errorf("converter error = %+v, want ScanRow from %s to *map[string]string", *conv, chType)
	}
}
