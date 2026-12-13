package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/compatibility/prometheus/parseparity"
	"github.com/tsouza/cerberus/internal/promql/promparse"
)

// modelServer answers each parse-boundary request with the in-process
// model's answer, rewritten by edit: a stand-in for a server that answers
// as upstream does (edit nil) or one that diverges.
func modelServer(t *testing.T, edit func(parseparity.Answer) parseparity.Answer) string {
	t.Helper()
	m := parseparity.NewModel(promparse.Options())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		a := m.Predict(parseparity.Endpoint(r.URL.Path), r.PostForm.Get("query"))
		if edit != nil {
			a = edit(a)
		}
		if a.Status == 0 {
			a.Status = http.StatusOK
		}
		env := map[string]any{"status": "success"}
		if a.Refused() {
			env = map[string]any{"status": "error", "errorType": a.ErrorType, "error": a.Error}
		} else if r.URL.Path == string(parseparity.FormatQuery) {
			env["data"] = a.Formatted
		}
		w.WriteHeader(a.Status)
		_ = json.NewEncoder(w).Encode(env)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestRun pins the driver's verdicts: two servers that answer alike pass;
// a cerberus whose error text drops the `query` envelope fails the run.
func TestRun(t *testing.T) {
	t.Parallel()
	ref := modelServer(t, nil)
	for _, tc := range []struct {
		name     string
		cerberus string
		wantErr  string
	}{
		{"the same answers", modelServer(t, nil), ""},
		{"a parse error without the query envelope", modelServer(t, func(a parseparity.Answer) parseparity.Answer {
			a.Error = strings.TrimPrefix(a.Error, `invalid parameter "query": `)
			return a
		}), "answered other than the reference"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			report := filepath.Join(t.TempDir(), "report.json")
			err := run([]string{
				"-ref", ref, "-ref-service", "prometheus-unquoted-names", "-compose", "../../docker-compose.yml",
				"-cerberus", tc.cerberus, "-report", report,
			})
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("run = %v, want %q", err, tc.wantErr)
			}
			if _, err := os.Stat(report); err != nil {
				t.Fatalf("no report written: %v", err)
			}
		})
	}
	if err := run([]string{"-ref", ref}); err == nil {
		t.Fatal("run accepted missing flags")
	}
}
