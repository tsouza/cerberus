package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// backend answers every instant query with status and a Prometheus error
// envelope of errorType.
func backend(t *testing.T, status int, errorType string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" || r.URL.Query().Get("query") == "" || r.URL.Query().Get("time") == "" {
			http.Error(w, "unexpected request "+r.URL.String(), http.StatusTeapot)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"status":"error","errorType":"` + errorType + `","error":"x"}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func corpus(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "fragments"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"header.yml":                  "# test\ntest_cases:\n",
		"manifest.txt":                "000-functions.yml\n",
		"fragments/000-functions.yml": "  - query: 'label_replace(x, \"d\", \"$1\", \"s\", \"(\")'\n    should_fail: true\n    expect_status: 422\n    expect_error_type: execution\n  - query: '1'\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestRun pins the driver's verdicts: both backends answering the pinned
// status and errorType passes; either backend answering anything else —
// a 502 included, which the upstream tester's should_fail accepts —
// fails the run.
func TestRun(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		cerberus string
		wantErr  string
	}{
		{"both answer the pinned 422 execution", backend(t, http.StatusUnprocessableEntity, "execution"), ""},
		{"cerberus 502 internal", backend(t, http.StatusBadGateway, "internal"), "answered other than the corpus pins"},
		{"cerberus 422 with another errorType", backend(t, http.StatusUnprocessableEntity, "bad_data"), "answered other than the corpus pins"},
		{"cerberus unreachable", "http://127.0.0.1:1", "answered other than the corpus pins"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			report := filepath.Join(t.TempDir(), "report.json")
			err := run([]string{
				"-source", corpus(t),
				"-ref", backend(t, http.StatusUnprocessableEntity, "execution"),
				"-cerberus", tc.cerberus,
				"-end", "2026-05-11T01:00:00Z",
				"-report", report,
			})
			if tc.wantErr == "" && err != nil {
				t.Fatalf("run: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("run error = %v; want %q", err, tc.wantErr)
			}
			if _, statErr := os.Stat(report); statErr != nil {
				t.Fatalf("report not written: %v", statErr)
			}
		})
	}
}

// TestRun_RepositoryCorpusPinsAnError keeps the driver from passing
// vacuously: the repository corpus carries at least one pinned error.
func TestRun_RepositoryCorpusPinsAnError(t *testing.T) {
	t.Parallel()

	report := filepath.Join(t.TempDir(), "report.json")
	ok := backend(t, http.StatusUnprocessableEntity, "execution")
	if err := run([]string{
		"-source", filepath.Join("..", "..", "query-corpus"),
		"-ref", ok, "-cerberus", ok,
		"-end", "2026-05-11T01:00:00Z",
		"-report", report,
	}); err != nil {
		t.Fatalf("run over the repository corpus: %v", err)
	}
}
