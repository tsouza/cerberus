//go:build integration

package chserver

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// stageReadBuilds are the builds the sentinel runs on: the oldest LTS line
// cerberus supports and the line its releases are measured on.
var stageReadBuilds = []string{
	"clickhouse/clickhouse-server:26.3.17.56-alpine",
	"clickhouse/clickhouse-server:26.8.36.3-alpine",
}

// stageReadShape is one range aggregation whose pipeline runs a stage that
// deletes or extracts labels, and the statement main sends for it over the
// seeded window: cerberus's statement before every pipeline stage ran in
// ClickHouse, when `| drop` and `| keep` narrowed only the series identity
// and a metric query ignored `| pattern`.
type stageReadShape struct {
	query     string
	reference string
	// levels reports whether the query answers one series per
	// detected_level, each counting that level's lines; otherwise it
	// answers one series counting every line.
	levels bool
}

var stageReadShapes = []stageReadShape{
	{
		query:     `sum(count_over_time({job="wide"} | drop detected_level="info" [5m]))`,
		reference: "testdata/drop_detected_level_count_main.sql",
	},
	{
		query:     `sum by (detected_level) (count_over_time({job="wide"} | keep detected_level, job [5m]))`,
		reference: "testdata/keep_detected_level_count_main.sql",
		levels:    true,
	},
	{
		query:     `sum(count_over_time({job="wide"} | pattern "<word> <_>" | word="request" [5m]))`,
		reference: "testdata/pattern_label_filter_count_main.sql",
	},
}

// The seeded stream: stageReadRows lines of job="wide" spread over the
// window, each carrying stageReadMetadataKeys structured-metadata
// attributes besides its level, so LogAttributes dwarfs every column the
// range aggregation reads. The level cycles through stageReadLevels.
const (
	stageReadRows         = 98_304 // twelve 8192-row granules
	stageReadMetadataKeys = 16
	stageReadWindow       = time.Hour
	stageReadStep         = 5 * time.Minute
)

var (
	stageReadLevels = []string{"info", "warn", "error"}
	stageReadStart  = time.Date(2026, time.May, 11, 0, 0, 0, 0, time.UTC)
)

// TestStageMetadataReadBytes runs each of stageReadShapes through the Loki
// handler and requires it to read no more bytes than main's statement for
// the same request reads on the same server, under the settings the
// handler's statement ran with. The detected_level source reads five keys
// of LogAttributes; read in the scope that reads the table, each key is
// its own subcolumn. A stage that deletes labels also deletes them from the
// structured metadata, a whole-map read of LogAttributes that the range
// aggregation never reads; counted as a read of the stage, it kept the level
// source out of the table's scope, and the statement read LogAttributes
// whole: 3.5 times main's bytes on the wide rig. A filter on a captured
// label checks whether the structured metadata already holds the name, a
// read of the map's keys subcolumn; through mapContains it reads
// LogAttributes whole beside the line. The step equals the range,
// so the windows tile the seeded span and every line is counted once.
func TestStageMetadataReadBytes(t *testing.T) {
	for _, image := range stageReadBuilds {
		t.Run(image, func(t *testing.T) {
			ctx := context.Background()
			s := startServer(ctx, t, image)
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Logs}); err != nil {
				t.Fatalf("apply the logs schema: %v", err)
			}
			seedStageRead(ctx, t, s)
			mux := logFilterOrderMux(t, s, true)
			for _, shape := range stageReadShapes {
				t.Run(shape.query, func(t *testing.T) {
					reference, err := os.ReadFile(shape.reference)
					if err != nil {
						t.Fatalf("read main's statement: %v", err)
					}
					var body struct {
						Data struct {
							Result []struct {
								Metric map[string]string `json:"metric"`
								Values [][2]any          `json:"values"`
							} `json:"result"`
						} `json:"data"`
					}
					s.dropConditionCache(ctx, t)
					readBytes, settings := s.stageReadQuery(ctx, t, mux, shape.query, &body)
					want := map[string]int{"": stageReadRows}
					if shape.levels {
						want = map[string]int{}
						for _, level := range stageReadLevels {
							want[level] = stageReadRows / len(stageReadLevels)
						}
					}
					got := map[string]int{}
					for _, series := range body.Data.Result {
						for _, v := range series.Values {
							got[series.Metric["detected_level"]] += stageReadSample(t, v[1])
						}
					}
					if !maps.Equal(got, want) {
						t.Errorf("the query counted %v lines by detected_level; want %v", got, want)
					}
					s.dropConditionCache(ctx, t)
					mainBytes := s.stageReadReference(ctx, t, strings.TrimSpace(string(reference)), settings)
					t.Logf("%s: the query read %d bytes; main's statement %d", s.version, readBytes, mainBytes)
					if readBytes > mainBytes {
						t.Errorf("the query read %d bytes, %.2fx the %d main's statement reads: "+
							"it read a structured-metadata map whole that it needs only by key", readBytes, float64(readBytes)/float64(mainBytes), mainBytes)
					}
				})
			}
		})
	}
}

// stageReadSample is a sample value of the answer as an integer.
func stageReadSample(t *testing.T, v any) int {
	t.Helper()
	text, ok := v.(string)
	if !ok {
		t.Fatalf("sample value %v is not a string", v)
	}
	n, err := strconv.Atoi(text)
	if err != nil {
		t.Fatalf("sample value %v: %v", v, err)
	}
	return n
}

// stageReadQuery sends query as a query_range over the seeded window,
// decodes the answer into out, and returns the bytes its statement read and
// the settings it ran with.
func (s *server) stageReadQuery(ctx context.Context, t *testing.T, mux *http.ServeMux, query string, out any) (uint64, map[string]string) {
	t.Helper()
	params := url.Values{
		"query": {query},
		"start": {strconv.FormatInt(stageReadStart.UnixNano(), 10)},
		"end":   {strconv.FormatInt(stageReadStart.Add(stageReadWindow).UnixNano(), 10)},
		"step":  {strconv.FormatFloat(stageReadStep.Seconds(), 'f', -1, 64)},
	}
	qid := "stage-read-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	req := httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?"+params.Encode(), nil).
		WithContext(chclient.WithQueryID(ctx, qid))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	s.flushLogs(ctx, t)
	var readBytes uint64
	var settings map[string]string
	if err := s.admin.Conn().QueryRow(ctx,
		"SELECT read_bytes, Settings FROM system.query_log WHERE type = 'QueryFinish' AND query_id = ?", qid).Scan(&readBytes, &settings); err != nil {
		t.Fatalf("read query_log for %s: %v", qid, err)
	}
	return readBytes, settings
}

// stageReadReference runs statement under settings, less the ones that
// name the query, and returns the bytes it read.
func (s *server) stageReadReference(ctx context.Context, t *testing.T, statement string, settings map[string]string) uint64 {
	t.Helper()
	qid := "stage-read-main-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	run := clickhouse.Settings{}
	for name, value := range settings {
		if name != "log_comment" && name != "query_id" {
			run[name] = value
		}
	}
	rows, err := s.admin.Conn().Query(clickhouse.Context(ctx, clickhouse.WithQueryID(qid), clickhouse.WithSettings(run)), statement)
	if err != nil {
		t.Fatalf("run main's statement: %v", err)
	}
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("run main's statement: %v", err)
	}
	_ = rows.Close()
	s.flushLogs(ctx, t)
	var readBytes uint64
	if err := s.admin.Conn().QueryRow(ctx,
		"SELECT read_bytes FROM system.query_log WHERE type = 'QueryFinish' AND query_id = ?", qid).Scan(&readBytes); err != nil {
		t.Fatalf("read query_log for %s: %v", qid, err)
	}
	return readBytes
}

// seedStageRead seeds the stream stageReadShapes select: line i at
// (i+1) steps of an even split of the window, so every line falls inside
// the first anchor's open start and on or before the last anchor.
func seedStageRead(ctx context.Context, t *testing.T, s *server) {
	t.Helper()
	const insert = `INSERT INTO otel_logs (Timestamp, ServiceName, Body, ResourceAttributes, LogAttributes) ` +
		`SELECT toDateTime64(?, 9) + toIntervalNanosecond((number + 1) * ?), 'wide-svc', concat('request ', toString(number)), ` +
		`map('job', 'wide', 'service.name', 'wide-svc'), ` +
		`mapConcat(map('level', ?[number % ? + 1]), ` +
		`mapFromArrays(arrayMap(i -> concat('request.attribute.', toString(i)), range(?)), ` +
		`arrayMap(i -> concat('attribute-value-', toString(i), '-of-request-', toString(number)), range(?)))) ` +
		`FROM numbers(?)`
	step := stageReadWindow / stageReadRows
	s.exec(ctx, t, insert, stageReadStart, step.Nanoseconds(), stageReadLevels, len(stageReadLevels),
		stageReadMetadataKeys, stageReadMetadataKeys, stageReadRows)
	s.exec(ctx, t, "OPTIMIZE TABLE otel_logs FINAL")
}
