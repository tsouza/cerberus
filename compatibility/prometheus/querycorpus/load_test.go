package querycorpus

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const minimumRepositoryCases = 287

func TestLoadRepositoryCorpus(t *testing.T) {
	t.Parallel()

	raw, cases, err := Load(filepath.Join("..", "query-corpus"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(raw), "# Cerberus-side curated PromQL test queries") {
		t.Fatal("assembled corpus lost its policy header")
	}
	if len(cases) < minimumRepositoryCases {
		t.Fatalf("assembled corpus shrank to %d cases; floor is %d", len(cases), minimumRepositoryCases)
	}
}

func TestLoadOrdersFragmentsDeterministically(t *testing.T) {
	t.Parallel()

	dir := newCorpus(t, []string{"000-scalars.yml", "001-functions.yml"}, map[string]string{
		"001-functions.yml": "  - query: 'vector(1)'\n",
		"000-scalars.yml":   "  - query: '1'\n",
	})
	_, cases, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := []string{cases[0].Query, cases[1].Query}; got[0] != "1" || got[1] != "vector(1)" {
		t.Fatalf("case order = %v, want manifest order", got)
	}
}

func TestLoadFailsClosed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		manifest  []string
		fragments map[string]string
		mutate    func(t *testing.T, dir string)
		want      string
	}{
		{
			name:     "omitted fragment",
			manifest: []string{"000-scalars.yml", "001-functions.yml"},
			fragments: map[string]string{
				"000-scalars.yml": "  - query: '1'\n",
			},
			want: "roster mismatch",
		},
		{
			name:     "unlisted fragment",
			manifest: []string{"000-scalars.yml"},
			fragments: map[string]string{
				"000-scalars.yml":   "  - query: '1'\n",
				"001-functions.yml": "  - query: 'vector(1)'\n",
			},
			want: "roster mismatch",
		},
		{
			name:     "noncanonical order",
			manifest: []string{"001-functions.yml", "000-scalars.yml"},
			fragments: map[string]string{
				"000-scalars.yml":   "  - query: '1'\n",
				"001-functions.yml": "  - query: 'vector(1)'\n",
			},
			want: "index 001, want 000",
		},
		{
			name:     "duplicate case",
			manifest: []string{"000-scalars.yml", "001-functions.yml"},
			fragments: map[string]string{
				"000-scalars.yml":   "  - query: '1'\n",
				"001-functions.yml": "  - query: '1'\n",
			},
			want: "duplicates test case",
		},
		{
			name:     "empty fragment",
			manifest: []string{"000-scalars.yml"},
			fragments: map[string]string{
				"000-scalars.yml": "\n",
			},
			want: "is empty",
		},
		{
			name:     "malformed yaml",
			manifest: []string{"000-scalars.yml"},
			fragments: map[string]string{
				"000-scalars.yml": "  - query: [\n",
			},
			want: "decode assembled corpus",
		},
		{
			name:     "unexpected directory",
			manifest: []string{"000-scalars.yml"},
			fragments: map[string]string{
				"000-scalars.yml": "  - query: '1'\n",
			},
			mutate: func(t *testing.T, dir string) {
				t.Helper()
				if err := os.Mkdir(filepath.Join(dir, fragmentsDirname, "nested"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			want: "unexpected directory",
		},
		{
			name:      "error expectation on a case that should succeed",
			manifest:  []string{"000-scalars.yml"},
			fragments: map[string]string{"000-scalars.yml": "  - query: '1'\n    expect_status: 422\n    expect_error_type: execution\n"},
			want:      "require should_fail",
		},
		{
			name:      "error expectation naming a 5xx",
			manifest:  []string{"000-scalars.yml"},
			fragments: map[string]string{"000-scalars.yml": "  - query: '1'\n    should_fail: true\n    expect_status: 502\n    expect_error_type: internal\n"},
			want:      "not a 4xx status",
		},
		{
			name:      "error expectation without an error type",
			manifest:  []string{"000-scalars.yml"},
			fragments: map[string]string{"000-scalars.yml": "  - query: '1'\n    should_fail: true\n    expect_status: 422\n"},
			want:      "requires expect_error_type",
		},
		{
			name:      "error expectation over variants",
			manifest:  []string{"000-scalars.yml"},
			fragments: map[string]string{"000-scalars.yml": "  - query: '{{.x}}'\n    variant_args: ['x']\n    should_fail: true\n    expect_status: 422\n    expect_error_type: execution\n"},
			want:      "does not combine with variant_args",
		},
		{
			name:      "hollow corpus",
			manifest:  []string{"000-scalars.yml"},
			fragments: map[string]string{"000-scalars.yml": "  # no cases\n"},
			want:      "contains no test cases",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := newCorpus(t, tt.manifest, tt.fragments)
			if tt.mutate != nil {
				tt.mutate(t, dir)
			}
			_, _, err := Load(dir)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load() error = %v, want substring %q", err, tt.want)
			}
		})
	}
}

// TestLoadStripsErrorExpectationsForUpstream: the cases keep a case's
// error expectation, and the document assembled for the upstream tester,
// which accepts no unknown key, carries none of it.
func TestLoadStripsErrorExpectationsForUpstream(t *testing.T) {
	t.Parallel()

	dir := newCorpus(t, []string{"000-scalars.yml"}, map[string]string{
		"000-scalars.yml": "  - query: 'label_replace(x, \"d\", \"$1\", \"s\", \"(\")'\n    should_fail: true\n    expect_status: 422\n    expect_error_type: execution\n  - query: '1'\n",
	})
	upstream, cases, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := cases[0]; !got.ShouldFail || got.ExpectStatus != 422 || got.ExpectErrorType != "execution" {
		t.Fatalf("case = %+v; want the error expectation kept", got)
	}
	for _, key := range cerberusOnlyKeys {
		if strings.Contains(string(upstream), key) {
			t.Fatalf("upstream document carries %q:\n%s", key, upstream)
		}
	}
	if !strings.Contains(string(upstream), "should_fail: true") || !strings.Contains(string(upstream), "query: '1'") {
		t.Fatalf("upstream document lost upstream content:\n%s", upstream)
	}
}

func newCorpus(t *testing.T, manifest []string, fragments map[string]string) string {
	t.Helper()

	dir := t.TempDir()
	fragmentsDir := filepath.Join(dir, fragmentsDirname)
	if err := os.Mkdir(fragmentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, headerFilename), []byte("# test\ntest_cases:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, manifestFilename), []byte(strings.Join(manifest, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, contents := range fragments {
		if err := os.WriteFile(filepath.Join(fragmentsDir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
