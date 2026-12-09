//go:build chdb

package chclienttest

import (
	"context"
	"strings"
	"testing"
)

// nullableLabelMapSeedDDL carries the label map typed the way a metrics
// query that folds a Nullable column into its labels types it. No value is
// NULL: the native driver rejects the column by its type, not by its rows.
const nullableLabelMapSeedDDL = `CREATE TABLE nullable_label_map_probe (
    MetricName String,
    Attributes Map(String, Nullable(String)),
    TimeUnix DateTime64(9),
    Value Float64
) ENGINE = Memory;
INSERT INTO nullable_label_map_probe VALUES ('m', map('le', '0.5'), '2026-01-01 00:00:00', 1);`

// nullableLabelMapType is the column type the native driver refuses to scan
// into the map[string]string label destination.
const nullableLabelMapType = "Map(String, Nullable(String))"

// TestQueryRejectsNullableLabelMap pins the chDB client to the native
// driver's label-map scan contract: a `Map(String, Nullable(String))`
// Attributes column fails the query with an error naming the type, as the
// native chclient scan does, instead of decoding through the JSON round trip.
func TestQueryRejectsNullableLabelMap(t *testing.T) {
	c := NewChDB(t)
	c.Seed(t, nullableLabelMapSeedDDL)

	const query = `SELECT MetricName, Attributes, TimeUnix, Value FROM nullable_label_map_probe`
	got, err := c.Query(context.Background(), query)
	if err == nil {
		t.Fatalf("Query = %+v, nil; want an error naming %s", got, nullableLabelMapType)
	}
	if !strings.Contains(err.Error(), nullableLabelMapType) {
		t.Fatalf("Query error = %q; want it to name %s", err, nullableLabelMapType)
	}

	// The label-set decode binds the same destination.
	if _, err := c.QueryLabelSets(context.Background(), `SELECT Attributes FROM nullable_label_map_probe`); err == nil ||
		!strings.Contains(err.Error(), nullableLabelMapType) {
		t.Fatalf("QueryLabelSets error = %v; want it to name %s", err, nullableLabelMapType)
	}
}

// TestQueryAcceptsStringLabelMap is the control: the same rows with a
// `Map(String, String)` label map decode, and an empty Nullable-typed result
// decodes too, since the native driver only rejects the type when it scans
// a row.
func TestQueryAcceptsStringLabelMap(t *testing.T) {
	c := NewChDB(t)
	c.Seed(t, nullableLabelMapSeedDDL)

	got, err := c.Query(context.Background(),
		`SELECT MetricName, CAST(Attributes, 'Map(String, String)') AS Attributes, TimeUnix, Value FROM nullable_label_map_probe`)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(got) != 1 || got[0].Labels["le"] != "0.5" {
		t.Fatalf("Query = %+v; want one sample labelled le=0.5", got)
	}

	empty, err := c.Query(context.Background(),
		`SELECT MetricName, Attributes, TimeUnix, Value FROM nullable_label_map_probe WHERE Value < 0`)
	if err != nil {
		t.Fatalf("Query over an empty result: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("Query over an empty result = %+v; want none", empty)
	}
}
