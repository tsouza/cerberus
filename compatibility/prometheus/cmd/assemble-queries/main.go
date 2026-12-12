// Command assemble-queries materializes the fragmented PromQL compatibility
// corpus as the one YAML document expected by promql-compliance-tester.
//
// With -declared and -reference it leaves out every corpus query the
// declared-differences file (compatibility/prometheus/declared) records as
// a difference from that reference server, so the reference's corpus run
// compares only queries cerberus answers as that server does;
// cmd/declared-differences checks the left-out queries' answers instead.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"gopkg.in/yaml.v3"

	"github.com/tsouza/cerberus/compatibility/prometheus/declared"
	"github.com/tsouza/cerberus/compatibility/prometheus/querycorpus"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("assemble-queries", flag.ContinueOnError)
	flags.SetOutput(stderr)
	source := flags.String("source", "compatibility/prometheus/query-corpus", "query corpus directory")
	output := flags.String("output", "", "assembled YAML output path")
	declaredPath := flags.String("declared", "", "declared-differences file; with -reference, leaves out the queries declared different from that reference")
	reference := flags.String("reference", "", "the reference server the corpus runs against (stock or unquoted_names); requires -declared")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *output == "" {
		fmt.Fprintln(stderr, "-output is required")
		return 2
	}
	if (*declaredPath == "") != (*reference == "") {
		fmt.Fprintln(stderr, "-declared and -reference go together")
		return 2
	}

	raw, cases, err := querycorpus.Load(*source)
	if err != nil {
		fmt.Fprintf(stderr, "assemble PromQL compatibility corpus: %v\n", err)
		return 1
	}
	if *declaredPath != "" {
		raw, err = withoutDeclared(cases, *declaredPath, *reference)
		if err != nil {
			fmt.Fprintf(stderr, "assemble PromQL compatibility corpus: %v\n", err)
			return 1
		}
	}
	if err := os.WriteFile(*output, raw, 0o600); err != nil {
		fmt.Fprintf(stderr, "write assembled PromQL compatibility corpus: %v\n", err)
		return 1
	}
	return 0
}

// withoutDeclared renders cases without the queries declaredPath records as
// differences from reference. Every declared query must be a corpus query,
// so a declaration cannot outlive the case it was written for.
func withoutDeclared(cases []querycorpus.Case, declaredPath, reference string) ([]byte, error) {
	f, err := declared.Load(declaredPath)
	if err != nil {
		return nil, err
	}
	excluded, err := f.Excluded(reference)
	if err != nil {
		return nil, err
	}
	inCorpus := map[string]bool{}
	kept := make([]querycorpus.Case, 0, len(cases))
	for _, c := range cases {
		inCorpus[c.Query] = true
		if !excluded[c.Query] {
			kept = append(kept, c)
		}
	}
	for _, d := range f.Differences {
		if !inCorpus[d.Query] {
			return nil, fmt.Errorf("%s declares %q, which is not a corpus query", declaredPath, d.Query)
		}
	}
	return yaml.Marshal(struct {
		TestCases []querycorpus.Case `yaml:"test_cases"`
	}{kept})
}
