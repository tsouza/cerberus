package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tsouza/cerberus/compatibility/prometheus/declared"
)

const (
	testQuery = "sum(x.y)"
	testEnd   = "2026-05-11T01:00:00Z"
	okBody    = `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1778461200,"1"]}]}}`
	errBody   = `{"status":"error","errorType":"bad_data","error":"1:6: parse error: unexpected character: '.'"}`
)

// server answers every /api/v1/query with status and body, and records the
// query and time it was asked.
func server(t *testing.T, status int, body string, asked *[]string) string {
	t.Helper()
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		*asked = append(*asked, r.FormValue("query")+"@"+r.FormValue("time"))
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func writeDeclared(t *testing.T, answers map[string]declared.Answer) string {
	t.Helper()
	raw, err := json.Marshal(declared.File{Differences: []declared.Difference{{Query: testQuery, Answers: answers}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "declared.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func recorded() map[string]declared.Answer {
	ok := declared.Answer{Status: http.StatusOK, Data: json.RawMessage(`{"resultType":"vector","result":[{"metric":{},"value":[1778461200,"1"]}]}`)}
	return map[string]declared.Answer{
		declared.Cerberus:      ok,
		declared.Stock:         {Status: http.StatusBadRequest, Error: "1:6: parse error: unexpected character: '.'"},
		declared.UnquotedNames: ok,
	}
}

// TestRunPassesOnRecordedAnswersAndFailsOnDrift drives the driver against
// three fake servers: answering as recorded passes and asks each server the
// declared query at the end time; a server answering otherwise fails it.
func TestRunPassesOnRecordedAnswersAndFailsOnDrift(t *testing.T) {
	t.Parallel()

	var asked []string
	path := writeDeclared(t, recorded())
	cerberus := server(t, http.StatusOK, okBody, &asked)
	stock := server(t, http.StatusBadRequest, errBody, &asked)
	unquoted := server(t, http.StatusOK, okBody, &asked)
	var out bytes.Buffer
	args := []string{"-declared", path, "-cerberus", cerberus, "-stock", stock, "-unquoted-names", unquoted, "-end", testEnd}
	if err := run(args, &out); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	if len(asked) != len(recorded()) {
		t.Fatalf("asked %v, want each of the three servers once", asked)
	}
	for _, a := range asked {
		if a != testQuery+"@"+testEnd {
			t.Fatalf("asked %q, want %q", a, testQuery+"@"+testEnd)
		}
	}

	drifted := server(t, http.StatusOK, okBody, &asked) // the stock server now answers
	out.Reset()
	args = []string{"-declared", path, "-cerberus", cerberus, "-stock", drifted, "-unquoted-names", unquoted, "-end", testEnd}
	if err := run(args, &out); err == nil {
		t.Fatalf("run passed with the stock server answering otherwise than recorded:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "declared difference drifted") {
		t.Fatalf("output names no drift:\n%s", out.String())
	}
}

// TestRunRecordRewritesAnswers checks -record: it stores the live answers,
// and refuses a file whose entry would no longer differ from any reference.
func TestRunRecordRewritesAnswers(t *testing.T) {
	t.Parallel()

	var asked []string
	stale := recorded()
	stale[declared.Stock] = declared.Answer{Status: http.StatusBadRequest, Error: "an older message"}
	path := writeDeclared(t, stale)
	cerberus := server(t, http.StatusOK, okBody, &asked)
	stock := server(t, http.StatusBadRequest, errBody, &asked)
	unquoted := server(t, http.StatusOK, okBody, &asked)
	var out bytes.Buffer
	args := []string{"-declared", path, "-cerberus", cerberus, "-stock", stock, "-unquoted-names", unquoted, "-end", testEnd, "-record"}
	if err := run(args, &out); err != nil {
		t.Fatalf("run -record: %v", err)
	}
	f, err := declared.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Differences[0].Answers[declared.Stock]; !got.Equal(recorded()[declared.Stock]) {
		t.Fatalf("recorded stock answer %+v, want the live one", got)
	}

	same := server(t, http.StatusOK, okBody, &asked)
	args = []string{"-declared", path, "-cerberus", cerberus, "-stock", same, "-unquoted-names", unquoted, "-end", testEnd, "-record"}
	if err := run(args, &out); err == nil {
		t.Fatal("run -record wrote an entry that no longer differs from any reference")
	}
	if err := run([]string{"-declared", path}, &out); err == nil {
		t.Fatal("run accepted a missing -end")
	}
}
