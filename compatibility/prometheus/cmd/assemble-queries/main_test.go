package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/tsouza/cerberus/compatibility/prometheus/declared"
	"github.com/tsouza/cerberus/compatibility/prometheus/querycorpus"
)

func TestRunAssemblesRepositoryCorpus(t *testing.T) {
	t.Parallel()

	output := filepath.Join(t.TempDir(), "queries.yml")
	var stderr bytes.Buffer
	code := run([]string{
		"-source", filepath.Join("..", "..", "query-corpus"),
		"-output", output,
	}, &stderr)
	if code != 0 {
		t.Fatalf("run() code = %d, stderr = %q", code, stderr.String())
	}
	raw, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "\ntest_cases:\n") {
		t.Fatal("assembled output has no test_cases document")
	}
}

func TestRunFailsClosed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		code int
		want string
	}{
		{name: "missing output", code: 2, want: "-output is required"},
		{
			name: "missing source",
			args: []string{"-source", filepath.Join(t.TempDir(), "missing"), "-output", filepath.Join(t.TempDir(), "out")},
			code: 1,
			want: "assemble PromQL compatibility corpus",
		},
		{name: "invalid flag", args: []string{"-no-such-flag"}, code: 2, want: "flag provided but not defined"},
		{name: "declared without reference", args: []string{"-output", filepath.Join(t.TempDir(), "out"), "-declared", "x.json"}, code: 2, want: "-declared and -reference go together"},
		{
			name: "unknown reference",
			args: []string{"-source", filepath.Join("..", "..", "query-corpus"), "-output", filepath.Join(t.TempDir(), "out"), "-declared", filepath.Join("..", "..", "declared-differences.json"), "-reference", "other"},
			code: 1,
			want: "unknown reference other",
		},
		{
			name: "missing declared file",
			args: []string{"-source", filepath.Join("..", "..", "query-corpus"), "-output", filepath.Join(t.TempDir(), "out"), "-declared", filepath.Join(t.TempDir(), "missing.json"), "-reference", "stock"},
			code: 1,
			want: "read declared differences",
		},
		{
			name: "declared query outside the corpus",
			args: []string{"-source", filepath.Join("..", "..", "query-corpus"), "-output", filepath.Join(t.TempDir(), "out"), "-declared", declaredOutsideCorpus(t), "-reference", "stock"},
			code: 1,
			want: "which is not a corpus query",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stderr bytes.Buffer
			if got := run(tt.args, &stderr); got != tt.code {
				t.Fatalf("run() code = %d, want %d; stderr = %q", got, tt.code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tt.want) {
				t.Fatalf("run() stderr = %q, want substring %q", stderr.String(), tt.want)
			}
		})
	}
}

// TestRunLeavesOutDeclaredDifferences assembles the repository corpus for
// each reference and requires it to hold every corpus case except the
// queries declared different from that reference.
func TestRunLeavesOutDeclaredDifferences(t *testing.T) {
	t.Parallel()

	declaredPath := filepath.Join("..", "..", "declared-differences.json")
	f, err := declared.Load(declaredPath)
	if err != nil {
		t.Fatal(err)
	}
	_, all, err := querycorpus.Load(filepath.Join("..", "..", "query-corpus"))
	if err != nil {
		t.Fatal(err)
	}
	for _, reference := range declared.References {
		t.Run(reference, func(t *testing.T) {
			t.Parallel()
			output := filepath.Join(t.TempDir(), "queries.yml")
			var stderr bytes.Buffer
			if code := run([]string{"-source", filepath.Join("..", "..", "query-corpus"), "-output", output, "-declared", declaredPath, "-reference", reference}, &stderr); code != 0 {
				t.Fatalf("run() code = %d, stderr = %q", code, stderr.String())
			}
			raw, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				TestCases []querycorpus.Case `yaml:"test_cases"`
			}
			if err := yaml.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			excluded, err := f.Excluded(reference)
			if err != nil {
				t.Fatal(err)
			}
			if len(excluded) == 0 {
				t.Fatalf("no query is declared different from %s; the run would leave nothing out", reference)
			}
			// The tester's document carries the upstream case fields only:
			// a case's error expectation is cerberus's (cmd/error-parity).
			var want []querycorpus.Case
			for _, c := range all {
				if !excluded[c.Query] {
					c.ExpectStatus, c.ExpectErrorType = 0, ""
					want = append(want, c)
				}
			}
			if bytes.Contains(raw, []byte("expect_status")) || bytes.Contains(raw, []byte("expect_error_type")) {
				t.Fatalf("the document for %s carries a cerberus-only key the upstream tester refuses", reference)
			}
			if !reflect.DeepEqual(got.TestCases, want) {
				t.Fatalf("assembled %d cases, want the %d corpus cases not declared different from %s", len(got.TestCases), len(want), reference)
			}
		})
	}
}

// declaredOutsideCorpus writes a declared-differences file whose one query
// is not in the repository corpus.
func declaredOutsideCorpus(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "declared.json")
	body := `{"differences":[{"query":"not_a_corpus_query","answers":{` +
		`"cerberus":{"status":200,"data":[]},"stock":{"status":400,"error":"x"},"unquoted_names":{"status":200,"data":[]}}}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
