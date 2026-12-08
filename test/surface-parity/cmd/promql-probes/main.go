// Command promql-probes prints, as JSON, every PromQL symbol the
// flag-enabled reference verdict artifact covers with the probe query that
// decides its verdict ([surfaceparity.PromQLReferenceProbes]).
// .github/scripts/promql-surface-gate.mjs runs it in regenerate mode.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	surfaceparity "github.com/tsouza/cerberus/test/surface-parity"
)

func main() {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(surfaceparity.PromQLReferenceProbes()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
