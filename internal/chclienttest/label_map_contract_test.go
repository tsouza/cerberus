//go:build chdb

package chclienttest

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// labelMapProbeSeedDDL carries one label map typed the way a metrics query
// that folds a Nullable column into its labels types it, and one typed as
// every production label map is. No value is NULL: the native driver
// rejects the Nullable column by its type, not by its rows.
const labelMapProbeSeedDDL = `CREATE TABLE label_map_probe (
    MetricName String,
    NullableAttrs Map(String, Nullable(String)),
    StringAttrs Map(String, String),
    TimeUnix DateTime64(9),
    Value Float64
) ENGINE = Memory;
INSERT INTO label_map_probe VALUES ('m', map('le', '0.5'), map('le', '0.5'), '2026-01-01 00:00:00', 1);`

// Column expressions for the probe queries: the Nullable-valued label map
// and the scannable one.
const (
	nullableLabelMap = "NullableAttrs"
	stringLabelMap   = "StringAttrs"
)

// nullableLabelMapType is the column type the native driver refuses to scan
// into the map[string]string label destination.
const nullableLabelMapType = "Map(String, Nullable(String))"

// emptyFilter keeps no row of label_map_probe.
const emptyFilter = " WHERE Value < 0"

// labelMapProbes are one query per Querier method that decodes a label
// map, and per label-map position it decodes, with the Nullable map at that
// position (labelMap) and the scannable map at every other.
func labelMapProbes(c *Client) map[string]func(ctx context.Context, labelMap, filter string) error {
	other := func(pos, at int, labelMap string) string {
		if pos == at {
			return labelMap
		}
		return stringLabelMap
	}
	probes := map[string]func(ctx context.Context, labelMap, filter string) error{
		"Query": func(ctx context.Context, labelMap, filter string) error {
			_, err := c.Query(ctx, "SELECT MetricName, "+labelMap+" AS Attributes, TimeUnix, Value FROM label_map_probe"+filter)
			return err
		},
		"QueryLabelSets": func(ctx context.Context, labelMap, filter string) error {
			_, err := c.QueryLabelSets(ctx, "SELECT "+labelMap+" AS Attributes FROM label_map_probe"+filter)
			return err
		},
		"QueryIndexVolume": func(ctx context.Context, labelMap, filter string) error {
			_, err := c.QueryIndexVolume(ctx, "SELECT "+labelMap+" AS labels, toUInt64(1) AS bytes FROM label_map_probe"+filter)
			return err
		},
	}
	for _, at := range []int{exemplarAttributesColumn, exemplarExemplarAttributesColumn} {
		probes[fmt.Sprintf("QueryExemplars/column %d", at)] = func(ctx context.Context, labelMap, filter string) error {
			_, err := c.QueryExemplars(ctx, "SELECT MetricName, "+other(exemplarAttributesColumn, at, labelMap)+
				" AS Attributes, 'svc' AS ServiceName, TimeUnix AS Timestamp, Value, 'trace' AS TraceID, 'span' AS SpanID, "+
				other(exemplarExemplarAttributesColumn, at, labelMap)+" AS ExemplarAttributes FROM label_map_probe"+filter)
			return err
		}
	}
	for _, at := range []int{detectedFieldAttributesColumn, detectedFieldResourceColumn, detectedFieldLogfmtColumn, detectedFieldJSONColumn} {
		probes[fmt.Sprintf("QueryDetectedFieldRows/column %d", at)] = func(ctx context.Context, labelMap, filter string) error {
			_, err := c.QueryDetectedFieldRows(ctx, "SELECT 'line' AS Line, "+
				other(detectedFieldAttributesColumn, at, labelMap)+" AS log_attributes, "+
				other(detectedFieldResourceColumn, at, labelMap)+" AS stream_labels, "+
				other(detectedFieldLogfmtColumn, at, labelMap)+" AS logfmt_fields, "+
				other(detectedFieldJSONColumn, at, labelMap)+" AS json_fields FROM label_map_probe"+filter)
			return err
		}
	}
	return probes
}

// TestLabelMapScanContract pins the chDB client to the native driver's
// label-map scan contract on every Querier method that decodes a label map:
// a `Map(String, Nullable(String))` column at any label-map position fails
// with an error naming the type, as the native chclient scan does, instead
// of decoding through the JSON round trip — also when the result is empty,
// since the type is the query's whatever rows it returns. The same query
// over a `Map(String, String)` column decodes.
func TestLabelMapScanContract(t *testing.T) {
	c := NewChDB(t)
	c.Seed(t, labelMapProbeSeedDDL)
	ctx := context.Background()
	for name, probe := range labelMapProbes(c) {
		for _, filter := range []string{"", emptyFilter} {
			if err := probe(ctx, nullableLabelMap, filter); err == nil || !strings.Contains(err.Error(), nullableLabelMapType) {
				t.Errorf("%s over a Nullable label map (filter %q): error = %v; want one naming %s", name, filter, err, nullableLabelMapType)
			}
			if err := probe(ctx, stringLabelMap, filter); err != nil {
				t.Errorf("%s over a Map(String, String) label map (filter %q): %v", name, filter, err)
			}
		}
	}
}
