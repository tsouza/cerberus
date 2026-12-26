//go:build chdb_agpl_oracle

package spec

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestLokiReferenceStreams pins the streams the reference is shown for a
// seeded table: resource attributes under the names Loki's OTLP ingestion
// stores them by, the service name always, any other top-level column as a
// stream label only when a selector names it and the row has a value in it,
// and a refusal of a row the reference cannot be shown.
func TestLokiReferenceStreams(t *testing.T) {
	const table = "CREATE OR REPLACE TABLE otel_logs (Timestamp DateTime64(9) DEFAULT 0, Body String DEFAULT 'l', " +
		"TraceId String DEFAULT '', SeverityNumber UInt8 DEFAULT 0, SeverityText String DEFAULT '', ServiceName String DEFAULT '', " +
		"ResourceAttributes Map(String, String) DEFAULT map(), LogAttributes Map(String, String) DEFAULT map()) ENGINE = Memory"
	for name, tc := range map[string]struct {
		columns, values string
		selected        []string
		want            map[string]string
		refused         bool
		failed          bool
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
			columns: "TraceId, SeverityNumber", values: "'abc', 9", selected: []string{"job"}, want: map[string]string{},
		},
		"the service name is a label without being selected": {
			columns: "ServiceName", values: "'api'", selected: []string{"job"}, want: map[string]string{"service_name": "api"},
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
			columns: "LogAttributes", values: "map('k', 'v')", refused: true,
		},
		"an unselected severity is no label": {
			columns: "SeverityText", values: "'INFO'", want: map[string]string{},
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
			streams, err := readSeededStreams(db, tc.selected)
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

// TestLogQueryReads pins which log queries may be exempt because the
// reference has no `detected_level`: those that read its value, not those
// that only remove it or never name it.
func TestLogQueryReads(t *testing.T) {
	for query, want := range map[string]bool{
		`{job="api", TraceId!="x"}`:                                    false,
		`{job="api"} |= "detected_level"`:                              false,
		`{job="api"} | drop detected_level`:                            false,
		`{job="api"} | drop detected_level, job="api"`:                 false,
		`{job="api"} | keep detected_level`:                            false,
		`{job="api"} | level="error"`:                                  false,
		`{detected_level="error"}`:                                     true,
		`{job="api"} | detected_level="error"`:                         true,
		`{job="api"} | json | (status>400 or detected_level=~"err.+")`: true,
		`{job="api"} | drop detected_level="info"`:                     true,
		`{job="api"} | keep job, detected_level=~"e.+"`:                true,
		`{job="api"} | line_format "{{.detected_level}}"`:              true,
		`{job="api"} | label_format lvl=detected_level`:                true,
		`{job="api"} | label_format lvl="{{.detected_level}}"`:         true,
	} {
		got, err := logQueryReads(query, detectedLevelLabel)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		if got != want {
			t.Errorf("%s: reads the level = %t, want %t", query, got, want)
		}
	}
}

// lokiParityFixture runs query over one seeded row through the round trip
// and the comparison with the reference, as sql answers it, and returns the
// comparison's error.
func lokiParityFixture(t *testing.T, p *Parity, query, sql, expected string) error {
	t.Helper()
	body := "-- query.logql --\n" + query + "\n-- seed --\n" +
		"CREATE OR REPLACE TABLE otel_logs (Timestamp DateTime64(9), Body String, TraceId String, " +
		"ResourceAttributes Map(String, String)) ENGINE = Memory;\n" +
		"INSERT INTO otel_logs VALUES ('2026-01-01 00:00:00', 'l', 'abc', map('job', 'api'));\n" +
		"-- expected_rows --\n" + expected + "\n-- sql --\n" + sql + "\n"
	path := filepath.Join(t.TempDir(), "loki_parity.txtar")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
	return runParity(t, c, p, ParityEval{Start: at, End: at}, RunRoundTripSQL(t, c, sql, nil))
}

const lokiFixtureLogSQL = "SELECT Body AS Line, ResourceAttributes AS Attributes, Timestamp AS TimeUnix, " +
	"'{}' AS Metadata FROM otel_logs"

// TestLogDefectIsNotExemptAsMetadata runs a log query the reference and
// cerberus answer differently for a reason other than the level, and pins
// that it cannot be exempted as one the reference has no metadata for.
func TestLogDefectIsNotExemptAsMetadata(t *testing.T) {
	full := &Parity{Oracle: OracleLoki, Endpoint: EndpointInstant, Scope: ScopeFull}
	exemption := &ParityExempt{Reason: ReasonStructuredMetadataUnobservable, Detail: "synthetic"}
	const row = `[["l", {"job": "api"}, "2026-01-01T00:00:00Z", {}]]`

	defect := lokiParityFixture(t, full, `{job="api", TraceId!="x"}`, lokiFixtureLogSQL, row)
	if !errors.Is(defect, errParityDisagreement) {
		t.Fatalf("err = %v, want a disagreement", defect)
	}
	if err := exemptionVerdict(&Case{Name: "synthetic"}, exemption, full, defect); err == nil {
		t.Fatal("a log answer that disagrees without reading the level was accepted as exempt")
	}
	reads := lokiParityFixture(t, full, `{job="api"} | detected_level!=""`, lokiFixtureLogSQL, row)
	if err := exemptionVerdict(&Case{Name: "synthetic"}, exemption, full, reads); err != nil {
		t.Fatalf("a log answer that depends on the level: %v", err)
	}
}

// TestExceptDetectedLevelScopeRejections pins that the scope applies to a
// LogQL log query and nothing else.
func TestExceptDetectedLevelScopeRejections(t *testing.T) {
	t.Run("a metric query", func(t *testing.T) {
		p := &Parity{Oracle: OracleLoki, Endpoint: EndpointInstant, Scope: ScopeExceptDetectedLevel}
		err := lokiParityFixture(t, p, `count_over_time({job="api"}[5m])`,
			"SELECT ResourceAttributes AS Attributes, toFloat64(1) AS Value FROM otel_logs", `[[{"job": "api"}, 1]]`)
		if err == nil || !strings.Contains(err.Error(), "its query is a metric query") {
			t.Fatalf("err = %v, want the scope rejected on a metric query", err)
		}
	})
	for _, oracle := range []string{OraclePrometheus, OracleTempo} {
		t.Run(oracle, func(t *testing.T) {
			p := &Parity{Oracle: oracle, Endpoint: EndpointInstant, Scope: ScopeExceptDetectedLevel}
			err := lokiParityFixture(t, p, `{job="api"}`, lokiFixtureLogSQL, `[["l", {"job": "api"}, "2026-01-01T00:00:00Z", {}]]`)
			if err == nil || !strings.Contains(err.Error(), "applies to a LogQL log query only") {
				t.Fatalf("err = %v, want the scope rejected on another oracle", err)
			}
		})
	}
}
