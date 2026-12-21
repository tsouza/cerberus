package latencygate

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"sync"
)

// NoiseBars is each shape's own noise bar, per ClickHouse line and metric:
// how far the shape's change moved, either way, across the calibration runs
// (gate runs whose base and head are the same build), times Margin. A noisy
// metric's change counts only past its shape's bar (Rule.bar), so a shape the
// calibration saw swing by 30% is not judged regressed by a 30% swing.
//
// The file is generated (`go run ./test/perf/latencygate/calibrate -bars`)
// from the calibration runs it names, never edited by hand.
type NoiseBars struct {
	// Runs are the calibration runs the bars were read from.
	Runs []string `json:"runs"`
	// Margin is the multiple of a shape's largest calibration change, on the
	// log scale, its bar sits at (DeriveMargin).
	Margin float64 `json:"margin"`
	// Bars maps a ClickHouse line, then a shape ID, to the bar of each
	// metric (MetricCPU, MetricMemory), as relative changes.
	Bars map[string]map[string]map[string]float64 `json:"bars"`
}

// For is the noise bar of one metric of one shape on one line, 0 when the
// calibration did not measure it: a shape the corpus gained after the
// calibration is judged by its threshold and the floor alone.
func (b NoiseBars) For(line, shape, metric string) float64 {
	return b.Bars[line][shape][metric]
}

// NoiseBarsFile is where the gate's noise bars are committed, relative to
// this package.
const NoiseBarsFile = "noise_bars.json"

//go:embed noise_bars.json
var noiseBarsJSON []byte

// GateNoiseBars is the committed noise bars the gate judges with.
var GateNoiseBars = sync.OnceValue(func() NoiseBars {
	var b NoiseBars
	if err := json.Unmarshal(noiseBarsJSON, &b); err != nil {
		panic(fmt.Sprintf("latencygate: %s does not parse: %v", NoiseBarsFile, err))
	}
	return b
})

// WriteNoiseBars writes b to path as indented JSON.
func WriteNoiseBars(path string, b NoiseBars) error {
	buf, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal the noise bars: %w", err)
	}
	if err := os.WriteFile(path, append(buf, '\n'), 0o600); err != nil { //nolint:gosec // the path the calibration command names
		return fmt.Errorf("write the noise bars: %w", err)
	}
	return nil
}
