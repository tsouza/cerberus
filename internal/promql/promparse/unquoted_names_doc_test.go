package promparse

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/promql/parser"
	"gopkg.in/yaml.v3"
)

const (
	coverageDoc   = "../../../docs/coverage.md"
	compatCompose = "../../../compatibility/prometheus/docker-compose.yml"

	// unquotedNamesHeading opens the docs/coverage.md section that lists the
	// unquoted-names extension.
	unquotedNamesHeading = "### PromQL: unquoted names (cerberus extension)"

	// unquotedNamesFlag is the reference server's feature flag for the
	// parser's EnableUnquotedUTF8Names.
	unquotedNamesFlag = "--enable-feature=promql-unquoted-utf8-names"

	// unquotedNamesService and stockService are the compatibility lane's two
	// reference servers: with the flag, and with Prometheus's default flags.
	unquotedNamesService = "prometheus-unquoted-names"
	stockService         = "prometheus"

	// rejectedCell is the table cell for a query a configuration rejects.
	rejectedCell = "rejected"

	// unquotedNamesColumns is the table's column count: the query, then the
	// answer of each of the three configurations.
	unquotedNamesColumns = 4
)

// codeSpan matches a table cell that is exactly one Markdown code span.
var codeSpan = regexp.MustCompile("^`([^`]+)`$")

// TestUnquotedNamesExtensionDocumented keeps docs/coverage.md's
// "unquoted names" section, cerberus's parser options and the compatibility
// reference server's flags in agreement.
//
// The section exists exactly when cerberus's parser reads a bare dotted
// metric name, and the reference server runs with the matching flag exactly
// then. Each table row is parsed with Prometheus's default options, with
// cerberus's [Options] and with upstream's unquoted-names option alone, and
// each cell must be that configuration's `/format_query` answer, or
// `rejected` for a parse error.
func TestUnquotedNamesExtensionDocumented(t *testing.T) {
	t.Parallel()

	doc, err := os.ReadFile(coverageDoc)
	if err != nil {
		t.Fatal(err)
	}
	compose, err := os.ReadFile(compatCompose)
	if err != nil {
		t.Fatal(err)
	}

	_, dottedErr := New().ParseExpr("http.server.duration")
	extension := dottedErr == nil
	section, documented := markdownSection(string(doc), unquotedNamesHeading)
	if extension != documented {
		t.Fatalf("cerberus's parser reads a bare dotted metric name: %v; %s documents %q: %v. "+
			"The extension and its documentation must change together.",
			extension, coverageDoc, unquotedNamesHeading, documented)
	}
	var model struct {
		Services map[string]struct {
			Command []string `yaml:"command"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(compose, &model); err != nil {
		t.Fatal(err)
	}
	// The lane's unquoted-names reference runs with the flag exactly when
	// cerberus parses unquoted names, and its stock reference never does.
	for service, want := range map[string]bool{unquotedNamesService: extension, stockService: false} {
		svc, ok := model.Services[service]
		if !ok {
			t.Fatalf("%s has no %s service", compatCompose, service)
		}
		if flagged := slices.Contains(svc.Command, unquotedNamesFlag); flagged != want {
			t.Fatalf("cerberus's parser reads a bare dotted metric name: %v; %s runs its %s service with %s: %v, want %v.",
				extension, compatCompose, service, unquotedNamesFlag, flagged, want)
		}
	}
	if !documented {
		return
	}

	rows := markdownTableRows(section)
	if len(rows) == 0 {
		t.Fatalf("%s section %q has no table", coverageDoc, unquotedNamesHeading)
	}
	configurations := []struct {
		name   string
		parser parser.Parser
	}{
		{"Prometheus default", parser.NewParser(parser.Options{EnableExperimentalFunctions: true})},
		{"Cerberus", New()},
		{"Prometheus with promql-unquoted-utf8-names", parser.NewParser(parser.Options{
			EnableExperimentalFunctions: true,
			EnableUnquotedUTF8Names:     true,
		})},
	}
	var extends, differsFromUpstream bool
	for _, row := range rows {
		if len(row) != unquotedNamesColumns {
			t.Fatalf("row %q has %d cells, want %d", row, len(row), unquotedNamesColumns)
		}
		query := codeSpan.FindStringSubmatch(row[0])
		if query == nil {
			t.Fatalf("row %q: the query cell is not one code span", row)
		}
		var answers [unquotedNamesColumns - 1]string
		for i, cfg := range configurations {
			cell := row[i+1]
			expr, err := cfg.parser.ParseExpr(query[1])
			got := rejectedCell
			if err == nil {
				got = "`" + expr.String() + "`"
			}
			answers[i] = got
			if got != cell {
				t.Errorf("%s answers %s for `%s`; %s says %s", cfg.name, got, query[1], coverageDoc, cell)
			}
		}
		extends = extends || (answers[0] == rejectedCell && answers[1] != rejectedCell)
		differsFromUpstream = differsFromUpstream || answers[1] != answers[2]
	}
	if !extends {
		t.Errorf("no row of %s's %q table is a query Prometheus's default configuration rejects and cerberus answers",
			coverageDoc, unquotedNamesHeading)
	}
	if !differsFromUpstream {
		t.Errorf("no row of %s's %q table shows the keyword-then-number reading where cerberus differs from upstream's option",
			coverageDoc, unquotedNamesHeading)
	}
}

// markdownSection returns the text from heading to the next heading, and
// whether heading occurs as a line.
func markdownSection(doc, heading string) (string, bool) {
	lines := strings.Split(doc, "\n")
	for i, line := range lines {
		if line != heading {
			continue
		}
		end := len(lines)
		for j := i + 1; j < len(lines); j++ {
			if strings.HasPrefix(lines[j], "#") {
				end = j
				break
			}
		}
		return strings.Join(lines[i+1:end], "\n"), true
	}
	return "", false
}

// markdownTableRows returns the cells of every body row of the Markdown
// tables in section, the header and separator rows left out.
func markdownTableRows(section string) [][]string {
	var rows [][]string
	inTable := false
	for line := range strings.SplitSeq(section, "\n") {
		if !strings.HasPrefix(line, "|") {
			inTable = false
			continue
		}
		if !inTable {
			inTable = true // the header row
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if strings.Trim(strings.Join(cells, ""), "-: ") == "" {
			continue // the separator row
		}
		rows = append(rows, cells)
	}
	return rows
}
