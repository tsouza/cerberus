package surfaceparity

import (
	"encoding/json"
	"os"
	"testing"

	promparser "github.com/prometheus/prometheus/promql/parser"
)

// promqlProbesOutEnv names the file TestPromQLReferenceProbes writes
// PromQLReferenceProbes to, as JSON, when set.
// .github/scripts/promql-surface-gate.mjs sets it in regenerate mode, so the
// gate probes every symbol the pinned parser defines rather than the
// symbols the committed inventory already records.
const promqlProbesOutEnv = "SURFACE_PROMQL_PROBES_OUT"

// TestPromQLReferenceProbes pins that PromQLReferenceProbes covers every
// parser.Functions function and every probed aggregator, each once with a
// probe, and writes the list where promqlProbesOutEnv names.
func TestPromQLReferenceProbes(t *testing.T) {
	probes := PromQLReferenceProbes()
	seen := map[string]bool{}
	for _, p := range probes {
		if p.Probe == "" || seen[p.Symbol] {
			t.Fatalf("probe %+v is empty or repeats its symbol", p)
		}
		seen[p.Symbol] = true
	}
	for name := range promparser.Functions {
		if !seen["fn:"+name] {
			t.Errorf("parser function %q has no probe", name)
		}
	}
	for _, op := range promAggregators {
		if !seen["agg:"+op] {
			t.Errorf("aggregator %q has no probe", op)
		}
	}
	out := os.Getenv(promqlProbesOutEnv)
	if out == "" {
		return
	}
	raw, err := json.MarshalIndent(probes, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	const probesFilePermissions = 0o600
	if err := os.WriteFile(out, append(raw, '\n'), probesFilePermissions); err != nil {
		t.Fatal(err)
	}
}
