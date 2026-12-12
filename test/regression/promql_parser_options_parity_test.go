package regression

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	promparser "github.com/prometheus/prometheus/promql/parser"
	"gopkg.in/yaml.v3"

	"github.com/tsouza/cerberus/internal/promql/promparse"
	parityoraclepromql "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// parserOptionsComposeFile is the compose file that starts the PromQL
// compatibility lane's reference servers.
const parserOptionsComposeFile = "../../compatibility/prometheus/docker-compose.yml"

// referenceServers are the compose services cerberus's PromQL answers are
// compared against.
var referenceServers = []string{"prometheus", "prometheus-unquoted-names"}

// recordedParserOptionDifference is one parser option in which cerberus
// parses differently from a reference server, on purpose. behaviour names
// what the difference changes; issue is the issue that decided it.
type recordedParserOptionDifference struct {
	server, option, behaviour string
	issue                     int
}

// recordedParserOptionDifferences is every recorded difference between
// cerberus's parser options and a reference server's. docs/compatibility.md
// § "Parser options" states each one. The spec oracle has none: it parses
// with cerberus's options.
var recordedParserOptionDifferences = []recordedParserOptionDifference{
	{
		server: "prometheus", option: "EnableUnquotedUTF8Names", issue: 4270,
		behaviour: "a metric or label name may hold Unicode letters and non-leading dots unquoted " +
			"(`http.server.duration`, `foo{service.name=\"api\"}`); the default server rejects " +
			"them, and each corpus query that differs is a declared difference " +
			"(compatibility/prometheus/declared-differences.json)",
	},
	{
		server: "prometheus", option: "UnquotedUTF8NamesKeywordThenNumber", issue: 4227,
		behaviour: "a keyword followed by a dot and a digit (`bool.5`, `offset.5`) reads as the " +
			"keyword and a number; the default server reads it the same way, because the option " +
			"has no effect without unquoted names, and no server flag sets it",
	},
	{
		server: "prometheus-unquoted-names", option: "UnquotedUTF8NamesKeywordThenNumber", issue: 4227,
		behaviour: "a keyword followed by a dot and a digit (`bool.5`, `offset.5`) reads as the " +
			"keyword and a number, where the unquoted-names server reads a metric name; no " +
			"server flag sets the option, and each corpus query that differs is a declared " +
			"difference (compatibility/prometheus/declared-differences.json)",
	},
}

// serverOnlyOptions are parser.Options fields no `--enable-feature` flag
// sets, with the reason: a reference server always runs with the field's
// zero value.
var serverOnlyOptions = map[string]string{
	"UnquotedUTF8NamesKeywordThenNumber": "a tsouza/prometheus fork option; upstream's server has no flag for it",
	"Functions":                          "the server parses with the default function set",
}

// TestPromQLParserOptionsMatchTheReferences compares the parser options
// cerberus parses with (promparse.Options), the options each compatibility
// reference server parses with (its compose `--enable-feature` flags, read
// through the pinned Prometheus server's own flag-to-option table), and the
// spec oracle's (parityoraclepromql.ParserOptions). The oracle must match
// cerberus exactly; a server may differ only by a recorded difference.
func TestPromQLParserOptionsMatchTheReferences(t *testing.T) {
	t.Parallel()
	flagOptions := serverFlagOptions(t)
	cerberus := promparse.Options()

	if diff := parserOptionDifferences(cerberus, parityoraclepromql.ParserOptions); len(diff) > 0 {
		t.Errorf("the spec oracle parses with options cerberus does not: %v. "+
			"test/spec/parityoracle/promql.ParserOptions must spell promparse.Options", diff)
	}
	for _, server := range referenceServers {
		opts := serverParserOptions(t, server, flagOptions)
		for _, option := range unrecordedParserOptionDifferences(server, cerberus, opts, recordedParserOptionDifferences) {
			t.Errorf("cerberus and the %s reference server differ in parser option %s "+
				"(cerberus %v, server %v), and recordedParserOptionDifferences does not record it. "+
				"Align the two, or record the difference with the behaviour it changes and its issue, "+
				"and state it in docs/compatibility.md § \"Parser options\"",
				server, option, optionValue(cerberus, option), optionValue(opts, option))
		}
	}
	for _, r := range recordedParserOptionDifferences {
		opts := serverParserOptions(t, r.server, flagOptions)
		if !slices.Contains(parserOptionDifferences(cerberus, opts), r.option) {
			t.Errorf("recorded difference %s on %s no longer differs; remove it and its docs/compatibility.md line", r.option, r.server)
		}
		if r.behaviour == "" || r.issue == 0 {
			t.Errorf("recorded difference %s on %s names no behaviour or issue", r.option, r.server)
		}
	}
}

// TestPromQLParserOptionsGateFailsOnASeededMismatch pins that the gate
// reports a difference nothing records: an option flipped on cerberus's
// side, an oracle option flipped away from cerberus's, and a recorded
// difference on one server not excusing another.
func TestPromQLParserOptionsGateFailsOnASeededMismatch(t *testing.T) {
	t.Parallel()
	flagOptions := serverFlagOptions(t)
	cerberus := promparse.Options()
	stock := serverParserOptions(t, "prometheus", flagOptions)

	flipped := cerberus
	flipped.EnableBinopFillModifiers = !flipped.EnableBinopFillModifiers
	if got := unrecordedParserOptionDifferences("prometheus", flipped, stock, recordedParserOptionDifferences); !slices.Equal(got, []string{"EnableBinopFillModifiers"}) {
		t.Errorf("a flipped EnableBinopFillModifiers reports %v unrecorded, want [EnableBinopFillModifiers]", got)
	}

	oracle := parityoraclepromql.ParserOptions
	oracle.EnableExperimentalFunctions = !oracle.EnableExperimentalFunctions
	if got := parserOptionDifferences(cerberus, oracle); !slices.Equal(got, []string{"EnableExperimentalFunctions"}) {
		t.Errorf("an oracle with EnableExperimentalFunctions flipped differs in %v, want [EnableExperimentalFunctions]", got)
	}

	onlyStock := []recordedParserOptionDifference{recordedParserOptionDifferences[0]}
	if got := unrecordedParserOptionDifferences("prometheus-unquoted-names", cerberus, stock, onlyStock); len(got) == 0 {
		t.Error("a difference recorded for the default server excused the unquoted-names server")
	}
}

// parserOptionDifferences returns the parser.Options fields a and b set
// differently, in declaration order.
func parserOptionDifferences(a, b promparser.Options) []string {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	var out []string
	for i, f := range reflect.VisibleFields(va.Type()) {
		if !reflect.DeepEqual(va.Field(i).Interface(), vb.Field(i).Interface()) {
			out = append(out, f.Name)
		}
	}
	return out
}

// unrecordedParserOptionDifferences returns the fields cerberus and server's
// options set differently that recorded does not record for server.
func unrecordedParserOptionDifferences(server string, cerberus, opts promparser.Options, recorded []recordedParserOptionDifference) []string {
	var out []string
	for _, option := range parserOptionDifferences(cerberus, opts) {
		if !slices.ContainsFunc(recorded, func(r recordedParserOptionDifference) bool {
			return r.server == server && r.option == option
		}) {
			out = append(out, option)
		}
	}
	return out
}

// optionValue returns the value opts holds in the field option.
func optionValue(opts promparser.Options, option string) any {
	v := reflect.ValueOf(opts)
	for i, f := range reflect.VisibleFields(v.Type()) {
		if f.Name == option {
			return v.Field(i).Interface()
		}
	}
	return nil
}

// serverParserOptions returns the parser options the compose service server
// parses with: the zero parser.Options the Prometheus server starts from,
// with each option its `--enable-feature` flags turn on.
func serverParserOptions(t *testing.T, server string, flagOptions map[string]string) promparser.Options {
	t.Helper()
	raw, err := os.ReadFile(parserOptionsComposeFile)
	if err != nil {
		t.Fatalf("read %s: %v", parserOptionsComposeFile, err)
	}
	var compose struct {
		Services map[string]struct {
			Command []string `yaml:"command"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatalf("parse %s: %v", parserOptionsComposeFile, err)
	}
	svc, ok := compose.Services[server]
	if !ok {
		t.Fatalf("%s has no service %q", parserOptionsComposeFile, server)
	}
	var opts promparser.Options
	v := reflect.ValueOf(&opts).Elem()
	for _, arg := range svc.Command {
		features, ok := strings.CutPrefix(arg, "--enable-feature=")
		if !ok {
			continue
		}
		for feature := range strings.SplitSeq(features, ",") {
			option, ok := flagOptions[feature]
			if !ok {
				continue
			}
			for i, f := range reflect.VisibleFields(v.Type()) {
				if f.Name == option {
					v.Field(i).SetBool(true)
				}
			}
		}
	}
	return opts
}

// serverFlagCaseRE matches one arm of the Prometheus server's feature-flag
// switch that sets a parser option: `case "<flag>":` followed by
// `c.parserOpts.<Option> = true`.
var serverFlagCaseRE = regexp.MustCompile(`case "([a-z0-9-]+)":\s*\n\s*c\.parserOpts\.(\w+) = true`)

// serverFlagOptions returns the pinned Prometheus server's feature flags
// that set a parser option, flag to option, read off its
// cmd/prometheus/main.go, and fails when a parser.Options field is neither
// set by a flag nor listed in serverOnlyOptions.
func serverFlagOptions(t *testing.T) map[string]string {
	t.Helper()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/prometheus/prometheus").Output()
	if err != nil {
		t.Fatalf("locate the pinned prometheus module: %v", err)
	}
	path := filepath.Join(strings.TrimSpace(string(out)), "cmd", "prometheus", "main.go")
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	flags := map[string]string{}
	set := map[string]bool{}
	for _, m := range serverFlagCaseRE.FindAllStringSubmatch(string(src), -1) {
		flags[m[1]] = m[2]
		set[m[2]] = true
	}
	for _, f := range reflect.VisibleFields(reflect.TypeFor[promparser.Options]()) {
		if !set[f.Name] && serverOnlyOptions[f.Name] == "" {
			t.Errorf("parser option %s is set by no flag of %s and is not in serverOnlyOptions: "+
				"classify it so the gate compares it", f.Name, path)
		}
	}
	return flags
}
