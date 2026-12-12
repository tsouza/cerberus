package declared

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/compatibility/prometheus/querycorpus"
)

const (
	declaredFile = "../declared-differences.json"
	corpusDir    = "../query-corpus"
	coverageDoc  = "../../../docs/coverage.md"

	// declaredHeading opens the docs/coverage.md table of declared
	// differences.
	declaredHeading = "#### Declared differences in the compatibility lane"

	// differsMark follows a reference's status in a docs/coverage.md cell
	// when its answer is not cerberus's.
	differsMark = " (differs)"
)

// TestRepositoryFileLoads loads the committed file: every entry records all
// three answers, differs from a reference, and names a corpus query.
func TestRepositoryFileLoads(t *testing.T) {
	t.Parallel()

	f, err := Load(declaredFile)
	if err != nil {
		t.Fatal(err)
	}
	_, cases, err := querycorpus.Load(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	inCorpus := map[string]bool{}
	for _, c := range cases {
		inCorpus[c.Query] = true
	}
	for _, d := range f.Differences {
		if !inCorpus[d.Query] {
			t.Errorf("%s declares %q, which is not a corpus query", declaredFile, d.Query)
		}
	}
}

// TestCoverageDocListsEveryDifference requires docs/coverage.md's table of
// declared differences to list exactly the file's queries, in its order,
// with each server's recorded status and the reference cells that differ
// from cerberus marked.
func TestCoverageDocListsEveryDifference(t *testing.T) {
	t.Parallel()

	f, err := Load(declaredFile)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(coverageDoc)
	if err != nil {
		t.Fatal(err)
	}
	rows := tableAfter(string(doc), declaredHeading)
	if len(rows) != len(f.Differences) {
		t.Fatalf("%s lists %d declared differences, %s declares %d", coverageDoc, len(rows), declaredFile, len(f.Differences))
	}
	for i, d := range f.Differences {
		row := rows[i]
		want := []string{
			"`" + strings.ReplaceAll(d.Query, "\n", `\n`) + "`",
			cell(d, Stock),
			strconv.Itoa(d.Answers[Cerberus].Status),
			cell(d, UnquotedNames),
		}
		if strings.Join(row, " | ") != strings.Join(want, " | ") {
			t.Errorf("%s row %d is\n  %s\nwant\n  %s", coverageDoc, i+1, strings.Join(row, " | "), strings.Join(want, " | "))
		}
	}
}

func cell(d Difference, reference string) string {
	c := strconv.Itoa(d.Answers[reference].Status)
	if d.DiffersFrom(reference) {
		c += differsMark
	}
	return c
}

// tableAfter returns the body rows of the first Markdown table after
// heading, each as trimmed cells.
func tableAfter(doc, heading string) [][]string {
	_, after, ok := strings.Cut(doc, "\n"+heading+"\n")
	if !ok {
		return nil
	}
	var rows [][]string
	header := true
	for line := range strings.SplitSeq(after, "\n") {
		if strings.HasPrefix(line, "#") {
			break
		}
		if !strings.HasPrefix(line, "|") {
			if rows != nil || !header {
				break
			}
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if header {
			header = false
			continue
		}
		if strings.Trim(strings.Join(cells, ""), "-: ") == "" {
			continue
		}
		rows = append(rows, cells)
	}
	return rows
}

// TestLoadRejects pins the file's validation: a query declared twice, an
// entry missing a server's answer, and an entry cerberus answers as both
// references do.
func TestLoadRejects(t *testing.T) {
	t.Parallel()

	same := `{"status":200,"data":{"resultType":"scalar","result":[1,"1"]}}`
	other := `{"status":400,"error":"bad"}`
	for name, body := range map[string]string{
		"duplicate":       `{"differences":[{"query":"q","answers":{"cerberus":` + same + `,"stock":` + other + `,"unquoted_names":` + same + `}},{"query":"q","answers":{"cerberus":` + same + `,"stock":` + other + `,"unquoted_names":` + same + `}}]}`,
		"missing answer":  `{"differences":[{"query":"q","answers":{"cerberus":` + same + `,"stock":` + other + `}}]}`,
		"no difference":   `{"differences":[{"query":"q","answers":{"cerberus":` + same + `,"stock":` + same + `,"unquoted_names":` + same + `}}]}`,
		"no entries":      `{"differences":[]}`,
		"unknown field":   `{"differences":[{"query":"q","extra":1,"answers":{"cerberus":` + same + `,"stock":` + other + `,"unquoted_names":` + same + `}}]}`,
		"data spelled as": `{"differences":[{"query":"q","answers":{"cerberus":` + same + `,"stock":{"status":200,"data":{"result":[1.0,"1"],"resultType":"scalar"}},"unquoted_names":` + same + `}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "declared.json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil {
				t.Fatalf("Load accepted %s", body)
			}
		})
	}
}

// TestExcluded checks that each reference's run leaves out exactly the
// queries cerberus answers differently from it.
func TestExcluded(t *testing.T) {
	t.Parallel()

	a := Answer{Status: 200, Data: []byte(`[1]`)}
	b := Answer{Status: 400, Error: "x"}
	f := File{Differences: []Difference{
		{Query: "stock only", Answers: map[string]Answer{Cerberus: a, Stock: b, UnquotedNames: a}},
		{Query: "unquoted only", Answers: map[string]Answer{Cerberus: a, Stock: a, UnquotedNames: b}},
		{Query: "both", Answers: map[string]Answer{Cerberus: a, Stock: b, UnquotedNames: b}},
		{Query: "unquoted rejects in other words", Answers: map[string]Answer{Cerberus: {Status: 400, Error: "y"}, Stock: a, UnquotedNames: {Status: 400, Error: "other text"}}},
	}}
	for reference, want := range map[string][]string{Stock: {"stock only", "both", "unquoted rejects in other words"}, UnquotedNames: {"unquoted only", "both"}} {
		got, err := f.Excluded(reference)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Errorf("%s excludes %v, want %v", reference, got, want)
		}
		for _, q := range want {
			if !got[q] {
				t.Errorf("%s does not exclude %q", reference, q)
			}
		}
	}
	if _, err := f.Excluded("other"); err == nil {
		t.Error("Excluded accepted an unknown reference")
	}
}

// TestAnswerEqual pins how two answers compare: as the corpus run compares
// them, series order aside and sample values within the tester's tolerance.
func TestAnswerEqual(t *testing.T) {
	t.Parallel()

	vec := func(s string) Answer {
		return Answer{Status: 200, Data: []byte(`{"resultType":"vector","result":` + s + `}`)}
	}
	a1 := `{"metric":{"i":"a"},"value":[10,"1"]}`
	b4 := `{"metric":{"i":"b"},"value":[10,"4"]}`
	for _, tc := range []struct {
		name string
		a, b Answer
		want bool
	}{
		{"series order", vec("[" + a1 + "," + b4 + "]"), vec("[" + b4 + "," + a1 + "]"), true},
		{"value within tolerance", vec(`[{"metric":{},"value":[10,"1.5707963265137548"]}]`), vec(`[{"metric":{},"value":[10,"1.5707963265137546"]}]`), true},
		{"value outside tolerance", vec(`[{"metric":{},"value":[10,"1.0"]}]`), vec(`[{"metric":{},"value":[10,"1.001"]}]`), false},
		{"timestamp", vec(`[{"metric":{},"value":[10,"1"]}]`), vec(`[{"metric":{},"value":[11,"1"]}]`), false},
		{"labels", vec("[" + a1 + "]"), vec(`[{"metric":{"i":"c"},"value":[10,"1"]}]`), false},
		{"missing series", vec("[" + a1 + "," + b4 + "]"), vec("[" + a1 + "]"), false},
		{"status", vec("[]"), Answer{Status: 400, Error: "x"}, false},
		{"error text", Answer{Status: 400, Error: "x"}, Answer{Status: 400, Error: "y"}, false},
		{"NaN", vec(`[{"metric":{},"value":[10,"NaN"]}]`), vec(`[{"metric":{},"value":[10,"NaN"]}]`), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.a.Equal(tc.b); got != tc.want {
				t.Fatalf("Equal = %v, want %v", got, tc.want)
			}
		})
	}
}
