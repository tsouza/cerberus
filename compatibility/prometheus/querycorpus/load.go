// Package querycorpus loads the conflict-resistant PromQL compatibility corpus.
package querycorpus

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	headerFilename   = "header.yml"
	manifestFilename = "manifest.txt"
	fragmentsDirname = "fragments"
)

var fragmentNameRE = regexp.MustCompile(`^([0-9]{3})-[a-z0-9]+(?:-[a-z0-9]+)*\.yml$`)

// Case is one upstream promql-compliance-tester test case, plus the
// cerberus-side error assertion a failing case may carry.
type Case struct {
	Query       string   `yaml:"query"`
	VariantArgs []string `yaml:"variant_args,omitempty"`
	ShouldFail  bool     `yaml:"should_fail,omitempty"`
	// ExpectStatus and ExpectErrorType, on a should_fail case, are the
	// HTTP status and `errorType` the reference answers the query with.
	// The upstream tester only checks that a should_fail query fails, so
	// cmd/error-parity asserts both backends answer exactly these. They
	// are not upstream fields: Load strips them from the document it
	// assembles for the tester.
	ExpectStatus    int    `yaml:"expect_status,omitempty"`
	ExpectErrorType string `yaml:"expect_error_type,omitempty"`
}

// upstreamCase is the case shape promql-compliance-tester accepts.
type upstreamCase struct {
	Query       string   `yaml:"query"`
	VariantArgs []string `yaml:"variant_args,omitempty"`
	ShouldFail  bool     `yaml:"should_fail,omitempty"`
}

type document struct {
	TestCases []Case `yaml:"test_cases"`
}

type upstreamDocument struct {
	TestCases []upstreamCase `yaml:"test_cases"`
}

// cerberusOnlyKeys are the Case keys the upstream tester does not accept.
var cerberusOnlyKeys = []string{"expect_status:", "expect_error_type:"}

// Load validates and assembles dir into the single YAML document consumed by
// promql-compliance-tester. The manifest is both the complete fragment roster
// and its canonical order; filesystem enumeration is never load-bearing. The
// returned document carries no cerberus-only key ([cerberusOnlyKeys]); the
// returned cases do.
func Load(dir string) ([]byte, []Case, error) {
	// dir is the explicit corpus root selected by the caller; filenames below
	// are fixed by this package or validated against fragmentNameRE.
	header, err := os.ReadFile(filepath.Join(dir, headerFilename)) //nolint:gosec // G304: trusted corpus root plus fixed filename
	if err != nil {
		return nil, nil, fmt.Errorf("read corpus header: %w", err)
	}
	if !bytes.HasSuffix(header, []byte("\ntest_cases:\n")) || bytes.Count(header, []byte("\ntest_cases:\n")) != 1 {
		return nil, nil, errors.New("corpus header must end with exactly one test_cases mapping key")
	}

	manifest, err := loadManifest(filepath.Join(dir, manifestFilename))
	if err != nil {
		return nil, nil, err
	}
	entries, err := os.ReadDir(filepath.Join(dir, fragmentsDirname))
	if err != nil {
		return nil, nil, fmt.Errorf("read corpus fragments: %w", err)
	}
	if err := validateRoster(manifest, entries); err != nil {
		return nil, nil, err
	}

	assembled := append([]byte(nil), header...)
	for _, name := range manifest {
		fragment, readErr := os.ReadFile(filepath.Join(dir, fragmentsDirname, name)) //nolint:gosec // G304: validated manifest filename under the trusted corpus root
		if readErr != nil {
			return nil, nil, fmt.Errorf("read corpus fragment %q: %w", name, readErr)
		}
		if len(bytes.TrimSpace(fragment)) == 0 {
			return nil, nil, fmt.Errorf("corpus fragment %q is empty", name)
		}
		if !bytes.HasSuffix(fragment, []byte("\n")) {
			return nil, nil, fmt.Errorf("corpus fragment %q must end with a newline", name)
		}
		assembled = append(assembled, fragment...)
	}

	cases, err := decodeCases(assembled)
	if err != nil {
		return nil, nil, err
	}
	upstream, err := upstreamDocumentFrom(assembled)
	if err != nil {
		return nil, nil, err
	}
	return upstream, cases, nil
}

// UpstreamDocument renders cases as a promql-compliance-tester document: the
// test_cases list in the tester's own case shape, without the cerberus-only
// keys ([cerberusOnlyKeys]) the tester refuses.
func UpstreamDocument(cases []Case) ([]byte, error) {
	out := make([]upstreamCase, len(cases))
	for i, c := range cases {
		out[i] = upstreamCase{Query: c.Query, VariantArgs: c.VariantArgs, ShouldFail: c.ShouldFail}
	}
	return yaml.Marshal(upstreamDocument{TestCases: out})
}

// upstreamDocumentFrom drops the lines carrying a cerberus-only key from the
// assembled corpus and proves the result decodes as an upstream document
// with no unknown field.
func upstreamDocumentFrom(assembled []byte) ([]byte, error) {
	lines := bytes.SplitAfter(assembled, []byte("\n"))
	out := make([]byte, 0, len(assembled))
	for _, line := range lines {
		trimmed := strings.TrimSpace(string(line))
		if slices.ContainsFunc(cerberusOnlyKeys, func(key string) bool { return strings.HasPrefix(trimmed, key) }) {
			continue
		}
		out = append(out, line...)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(out))
	decoder.KnownFields(true)
	var decoded upstreamDocument
	if err := decoder.Decode(&decoded); err != nil {
		return nil, fmt.Errorf("decode upstream corpus: %w", err)
	}
	return out, nil
}

func loadManifest(path string) ([]string, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // G304: internal fixed manifest path under the trusted corpus root
	if err != nil {
		return nil, fmt.Errorf("read corpus manifest: %w", err)
	}
	if !bytes.HasSuffix(raw, []byte("\n")) {
		return nil, errors.New("corpus manifest must end with a newline")
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) == 0 || lines[0] == "" {
		return nil, errors.New("corpus manifest is empty")
	}
	for i, name := range lines {
		match := fragmentNameRE.FindStringSubmatch(name)
		if match == nil {
			return nil, fmt.Errorf("corpus manifest entry %q is not NNN-family.yml", name)
		}
		index, _ := strconv.Atoi(match[1])
		if index != i {
			return nil, fmt.Errorf("corpus manifest entry %q has index %03d, want %03d", name, index, i)
		}
		if i > 0 && lines[i-1] >= name {
			return nil, fmt.Errorf("corpus manifest is not in unique canonical filename order at %q", name)
		}
	}
	return lines, nil
}

func validateRoster(manifest []string, entries []os.DirEntry) error {
	found := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			return fmt.Errorf("unexpected directory in corpus fragments: %q", entry.Name())
		}
		if fragmentNameRE.FindStringSubmatch(entry.Name()) == nil {
			return fmt.Errorf("unexpected file in corpus fragments: %q", entry.Name())
		}
		found = append(found, entry.Name())
	}
	sort.Strings(found)
	if len(found) != len(manifest) {
		return fmt.Errorf("corpus fragment roster mismatch: manifest=%v filesystem=%v", manifest, found)
	}
	for i := range manifest {
		if found[i] != manifest[i] {
			return fmt.Errorf("corpus fragment roster mismatch: manifest=%v filesystem=%v", manifest, found)
		}
	}
	return nil
}

func decodeCases(raw []byte) ([]Case, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	var decoded document
	if err := decoder.Decode(&decoded); err != nil {
		return nil, fmt.Errorf("decode assembled corpus: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("assembled corpus contains more than one YAML document")
		}
		return nil, fmt.Errorf("decode assembled corpus trailer: %w", err)
	}
	if len(decoded.TestCases) == 0 {
		return nil, errors.New("assembled corpus contains no test cases")
	}
	seen := make(map[string]int, len(decoded.TestCases))
	for i, testCase := range decoded.TestCases {
		if strings.TrimSpace(testCase.Query) == "" {
			return nil, fmt.Errorf("assembled corpus test case %d has an empty query", i)
		}
		if err := validateExpectation(testCase); err != nil {
			return nil, fmt.Errorf("assembled corpus test case %d (%q): %w", i, testCase.Query, err)
		}
		identity := testCase.Query + "\x00" + strings.Join(testCase.VariantArgs, "\x00") + "\x00" + strconv.FormatBool(testCase.ShouldFail)
		if previous, ok := seen[identity]; ok {
			return nil, fmt.Errorf("assembled corpus duplicates test case %d at index %d: %q", previous, i, testCase.Query)
		}
		seen[identity] = i
	}
	return decoded.TestCases, nil
}

// validateExpectation requires an error assertion to be complete, on a
// should_fail case without variants, and to name a 4xx status.
func validateExpectation(c Case) error {
	if c.ExpectStatus == 0 && c.ExpectErrorType == "" {
		return nil
	}
	switch {
	case !c.ShouldFail:
		return errors.New("expect_status / expect_error_type require should_fail: true")
	case c.ExpectStatus < http.StatusBadRequest || c.ExpectStatus >= http.StatusInternalServerError:
		return fmt.Errorf("expect_status %d is not a 4xx status", c.ExpectStatus)
	case c.ExpectErrorType == "":
		return errors.New("expect_status requires expect_error_type")
	case len(c.VariantArgs) > 0:
		return errors.New("expect_status asserts one concrete query and does not combine with variant_args")
	}
	return nil
}
