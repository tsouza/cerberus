package tempo_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chclient"
)

// TestSearch_RegroupEnvelope_SQLShape pins the statement a search ending in
// by() or coalesce() reads its envelope with: one aggregate per trace over the
// stage's own input, which reads no root span, since the summary lookup names every
// returned trace's root. Each query below would
// otherwise group by trace and key (or span) first, holding a representative
// span's name, ResourceAttributes and ParentSpanId per group, and fold the
// groups into traces in a second aggregate.
func TestSearch_RegroupEnvelope_SQLShape(t *testing.T) {
	t.Parallel()
	for _, q := range []string{
		`{ kind = server } >> { } | by(kind)`,
		`{ kind = server } >> { } | coalesce()`,
		`{ } | by(kind)`,
		`{ } | by(kind) | by(name)`,
		`{ } | coalesce()`,
		`{ span.http.status_code = 500 } | by(resource.service.name)`,
	} {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			sql := envelopeSQL(t, q)
			for _, absent := range []string{
				"GROUP BY `TraceId`, `GroupKey`",
				"GROUP BY `TraceId`, `SpanId`",
				"any(`SpanName`)",
				"any(`ResourceAttributes`",
				"any(`ParentSpanId`)",
				"AS `RootName`",
				"AS `RootMatched`",
			} {
				if strings.Contains(sql, absent) {
					t.Errorf("SQL contains %q:\n%s", absent, sql)
				}
			}
			if !strings.Contains(sql, "GROUP BY `TraceId`") {
				t.Errorf("SQL lacks the per-trace aggregate:\n%s", sql)
			}
		})
	}
}

// envelopeSQL drives one /api/search request for q and returns the statement
// that reads its per-trace envelope (TraceStartNs). A windowed search ending
// in by() or coalesce() over a structural relation reads it in the phase
// after it chose its traces, so the stub chooses one.
func envelopeSQL(t *testing.T, q string) string {
	t.Helper()
	stub := &stubQuerier{samples: []chclient.Sample{}, strings: []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}
	srv := newServer(stub, "v-test")
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/api/search?q=" + url.QueryEscape(q) + "&limit=20")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = readBody(t, resp)
	for _, sql := range stub.queriedSQLs {
		if strings.Contains(sql, "TraceStartNs") {
			return sql
		}
	}
	t.Fatalf("no statement read the per-trace envelope: %q", stub.queriedSQLs)
	return ""
}

// TestSearch_RegroupEnvelope_ScalarFilterKeepsGroups pins that a scalar
// filter after by() still reads each group's own value: the groups are
// computed first, filtered, and only then folded into traces.
func TestSearch_RegroupEnvelope_ScalarFilterKeepsGroups(t *testing.T) {
	t.Parallel()
	sql := searchSQL(t, "/api/search?q="+url.QueryEscape(`{ } | by(kind) | count() > 1`)+"&limit=20")
	if !strings.Contains(sql, "GROUP BY `TraceId`, `GroupKey`") {
		t.Errorf("SQL lacks the per-group aggregate:\n%s", sql)
	}
}
