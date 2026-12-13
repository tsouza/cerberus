package parseparity

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"github.com/prometheus/prometheus/promql/parser"
	"gopkg.in/yaml.v3"
)

// serverFlagCaseRE matches one arm of the Prometheus server's feature-flag
// switch that sets a parser option: `case "<flag>":` followed by
// `c.parserOpts.<Option> = true`.
var serverFlagCaseRE = regexp.MustCompile(`case "([a-z0-9-]+)":\s*\n\s*c\.parserOpts\.(\w+) = true`)

// FlagOptions returns the pinned Prometheus server's feature flags that set
// a parser option, flag to option, read off its cmd/prometheus/main.go, and
// that file's path.
func FlagOptions() (map[string]string, string, error) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/prometheus/prometheus").Output()
	if err != nil {
		return nil, "", fmt.Errorf("locate the pinned prometheus module: %w", err)
	}
	path := filepath.Join(strings.TrimSpace(string(out)), "cmd", "prometheus", "main.go")
	src, err := os.ReadFile(path) //nolint:gosec // G304: a fixed file of the pinned module
	if err != nil {
		return nil, "", fmt.Errorf("read %s: %w", path, err)
	}
	flags := map[string]string{}
	for _, m := range serverFlagCaseRE.FindAllStringSubmatch(string(src), -1) {
		flags[m[1]] = m[2]
	}
	return flags, path, nil
}

// ServerParserOptions returns the parser options the compose service server
// of composeFile parses with: the zero parser.Options the Prometheus server
// starts from, with each option its `--enable-feature` flags turn on
// (flagOptions, from FlagOptions).
func ServerParserOptions(composeFile, server string, flagOptions map[string]string) (parser.Options, error) {
	raw, err := os.ReadFile(composeFile) //nolint:gosec // G304: the caller's compose file
	if err != nil {
		return parser.Options{}, fmt.Errorf("read %s: %w", composeFile, err)
	}
	var compose struct {
		Services map[string]struct {
			Command []string `yaml:"command"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		return parser.Options{}, fmt.Errorf("parse %s: %w", composeFile, err)
	}
	svc, ok := compose.Services[server]
	if !ok {
		return parser.Options{}, fmt.Errorf("%s has no service %q", composeFile, server)
	}
	var opts parser.Options
	v := reflect.ValueOf(&opts).Elem()
	for _, arg := range svc.Command {
		features, ok := strings.CutPrefix(arg, "--enable-feature=")
		if !ok {
			continue
		}
		for feature := range strings.SplitSeq(features, ",") {
			if option, ok := flagOptions[feature]; ok {
				v.FieldByName(option).SetBool(true)
			}
		}
	}
	return opts, nil
}
