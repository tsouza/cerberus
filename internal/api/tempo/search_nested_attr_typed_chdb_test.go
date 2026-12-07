//go:build chdb

// chDB-backed pins for an event or link attribute compared with a number or
// a boolean (#4623). The OTel-CH Events / Links Attributes maps are
// String-valued; each comparison answers the spans reference Tempo answers
// instead of failing the search with ClickHouse's NO_COMMON_TYPE.
package tempo_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
)

// nestedTypedSeed is one trace `…e01` of three spans. Span `001` carries an
// event {code: 404, level: info} and a link {http_status: 200, relation:
// follows}; span `002` an event {code: 500, level: info} and a link
// {http_status: 900, relation: parent}; span `003` an event {flag: true}
// and no link. Every value is stored as text, as the OTel-CH exporter
// writes it.
const nestedTypedSeed = `CREATE TABLE otel_traces (
    Timestamp DateTime64(9),
    TraceId String,
    SpanId String,
    ParentSpanId String,
    SpanName String,
    SpanKind LowCardinality(String),
    ServiceName LowCardinality(String),
    ResourceAttributes Map(String, String),
    SpanAttributes Map(String, String),
    Duration Int64,
    StatusCode LowCardinality(String),
    StatusMessage String,
    ScopeName String,
    ScopeVersion String,
    ` + "`Events.Timestamp`" + ` Array(DateTime64(9)),
    ` + "`Events.Name`" + ` Array(LowCardinality(String)),
    ` + "`Events.Attributes`" + ` Array(Map(LowCardinality(String), String)),
    ` + "`Links.TraceId`" + ` Array(String),
    ` + "`Links.SpanId`" + ` Array(String),
    ` + "`Links.TraceState`" + ` Array(String),
    ` + "`Links.Attributes`" + ` Array(Map(LowCardinality(String), String))
) ENGINE = MergeTree ORDER BY (Timestamp, TraceId);
INSERT INTO otel_traces VALUES
    (toDateTime64('2026-05-01 11:00:00.000000001', 9), 'e0000000000000000000000000000e01', '0000000000000001', '',                 'root',  'Server', 'svc', map('service.name', 'svc'), map(), 3000000, 'Unset', '', '', '',
     [toDateTime64('2026-05-01 11:00:00.000000001', 9)], ['probe'], [map('code', '404', 'level', 'info')],
     ['f0000000000000000000000000000f01'], ['00000000000000f1'], [''], [map('http_status', '200', 'relation', 'follows')]),
    (toDateTime64('2026-05-01 11:00:00.000000002', 9), 'e0000000000000000000000000000e01', '0000000000000002', '0000000000000001', 'child', 'Client', 'svc', map('service.name', 'svc'), map(), 1000,    'Unset', '', '', '',
     [toDateTime64('2026-05-01 11:00:00.000000002', 9)], ['probe'], [map('code', '500', 'level', 'info')],
     ['f0000000000000000000000000000f01'], ['00000000000000f2'], [''], [map('http_status', '900', 'relation', 'parent')]),
    (toDateTime64('2026-05-01 11:00:00.000000003', 9), 'e0000000000000000000000000000e01', '0000000000000003', '0000000000000001', 'other', 'Client', 'svc', map('service.name', 'svc'), map(), 1000,    'Unset', '', '', '',
     [toDateTime64('2026-05-01 11:00:00.000000003', 9)], ['probe'], [map('flag', 'true')],
     [], [], [], []);`

// nestedTypedCases are the comparisons with the spansets reference Tempo
// answers over nestedTypedSeed. A literal on the left keeps its operator in
// the fetch layer, which fetches the spans the filter then rejects.
var nestedTypedCases = []struct{ query, want string }{
	// #4623's rows: a text value never equals or orders against a number,
	// and a text value is not a boolean.
	{`{ event.level = 1 }`, ""},
	{`{ event.level > 1 }`, ""},
	{`{ event.level = 1.5 }`, ""},
	{`{ link.relation = true }`, ""},
	// Every comparison operator against an int, attribute on the left.
	{`{ event.code = 500 }`, "e01: [] 002"},
	{`{ event.code != 500 }`, "e01: [] 001"},
	{`{ event.code < 500 }`, "e01: [] 001"},
	{`{ event.code <= 404 }`, "e01: [] 001"},
	{`{ event.code > 404 }`, "e01: [] 002"},
	{`{ event.code >= 500 }`, "e01: [] 002"},
	{`{ link.http_status > 500 }`, "e01: [] 002"},
	{`{ link.http_status <= 200 }`, "e01: [] 001"},
	// The literal on the left.
	{`{ 500 = event.code }`, "e01: [] 002"},
	{`{ 500 >= event.code }`, "e01: [] 002"},
	{`{ 500 < link.http_status }`, ""},
	// A boolean compares with the text the exporter stores for one.
	{`{ event.flag = true }`, "e01: [] 003"},
	{`{ true = event.flag }`, "e01: [] 003"},
}

func TestSearchNestedAttributeTyped_ChDB(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, nestedTypedSeed)
	h := tempo.New(c, schema.DefaultOTelTraces(), "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	for _, tc := range nestedTypedCases {
		t.Run(tc.query, func(t *testing.T) {
			if got := renderSpansets(t, srv, tc.query); got != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}
