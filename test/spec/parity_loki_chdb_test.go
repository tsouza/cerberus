//go:build chdb_agpl_oracle

package spec

import (
	"errors"
	"reflect"
	"testing"
)

// TestLokiReferenceStreams pins the streams the reference is shown for a
// seeded table: resource attributes under the names Loki's OTLP ingestion
// stores them by, a top-level column as a stream label only when a selector
// names it and the row has a value in it, and a refusal of a row the
// reference cannot be shown.
func TestLokiReferenceStreams(t *testing.T) {
	const table = "CREATE OR REPLACE TABLE otel_logs (Timestamp DateTime64(9) DEFAULT 0, Body String DEFAULT 'l', " +
		"TraceId String DEFAULT '', SeverityNumber UInt8 DEFAULT 0, SeverityText String DEFAULT '', ServiceName String DEFAULT '', " +
		"ResourceAttributes Map(String, String) DEFAULT map(), LogAttributes Map(String, String) DEFAULT map()) ENGINE = Memory"
	for name, tc := range map[string]struct {
		columns, values  string
		selected, opaque []string
		want             map[string]string
		refused          bool
		failed           bool
	}{
		"attribute names as OTLP ingestion stores them": {
			columns: "ResourceAttributes", values: "map('k8s.pod.name', 'p1', 'job', 'api', '1st', 'x')",
			want: map[string]string{"k8s_pod_name": "p1", "job": "api", "key_1st": "x"},
		},
		"a selected column is a label": {
			columns: "TraceId, SeverityNumber, ServiceName", values: "'abc', 9, 'api'",
			selected: []string{"TraceId", "SeverityNumber", "service_name", "job"},
			want:     map[string]string{"TraceId": "abc", "SeverityNumber": "9", "service_name": "api"},
		},
		"an unselected column is no label": {
			columns: "TraceId, ServiceName", values: "'abc', 'api'", selected: []string{"job"}, want: map[string]string{},
		},
		"a column at its default is no label": {
			columns: "Body", values: "'l'", selected: []string{"TraceId", "SeverityNumber"}, want: map[string]string{},
		},
		"one value under two spellings": {
			columns: "ServiceName, ResourceAttributes", values: "'api', map('service.name', 'api', 'service_name', 'api')",
			selected: []string{"service_name"}, want: map[string]string{"service_name": "api"},
		},
		"two values under one attribute name": {
			columns: "ResourceAttributes", values: "map('a.b', '1', 'a_b', '2')", failed: true,
		},
		"a column and an attribute that differ": {
			columns: "TraceId, ResourceAttributes", values: "'abc', map('TraceId', 'def')", selected: []string{"TraceId"}, failed: true,
		},
		"structured metadata": {
			columns: "LogAttributes", values: "map('k', 'v')", opaque: []string{colLogAttributes}, refused: true,
		},
		"a severity where it is opaque": {
			columns: "SeverityText", values: "'INFO'", opaque: []string{colLogAttributes, colSeverityText}, refused: true,
		},
		"a severity where it is not": {
			columns: "SeverityText", values: "'INFO'", opaque: []string{colLogAttributes}, want: map[string]string{},
		},
	} {
		t.Run(name, func(t *testing.T) {
			chdbEngineMu.Lock()
			defer chdbEngineMu.Unlock()
			db := OpenChDB(t)
			for _, stmt := range []string{table, "INSERT INTO otel_logs (" + tc.columns + ") VALUES (" + tc.values + ")"} {
				if _, err := db.Exec(stmt); err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			streams, err := readSeededStreams(db, tc.selected, tc.opaque)
			if tc.refused {
				if class, ok := refusalClassOf(err); !ok || class != refusalOpaqueColumn {
					t.Fatalf("err = %v, want the %s refusal", err, refusalOpaqueColumn)
				}
				return
			}
			if tc.failed {
				if err == nil || errors.Is(err, errParityRefusal) {
					t.Fatalf("streams = %v, err = %v, want an error that keeps no exemption live", streams, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(streams) != 1 || !reflect.DeepEqual(streams[0].Labels, tc.want) {
				t.Fatalf("streams = %v, want one labelled %v", streams, tc.want)
			}
		})
	}
}
