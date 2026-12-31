//go:build chdb

// Sentinel: a metrics query over a recursive structural relation (`>>`,
// `<<`) answers within the memory cerberus v1.25.0's statement for the same
// request takes at production scale.
//
// The relation reads its operands and walks the traces over the request
// window widened by the maximum trace duration, three hours of spans for a
// one-hour query. Its walks start only in the traces a counted span belongs
// to (chplan.StructuralJoin.AnswerTraces): started in every trace of the
// widened window, they hold three times the spans, past the default
// per-query memory cap on a deployment v1.25.0 answered on.
package perf

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/chdb-io/chdb-go/chdb"
)

// recursiveCostQuery is the metrics query the sentinel measures, over
// directCostSeed's corpus and the request window of the direct sentinel.
const recursiveCostQuery = `{ name = "op-0" } >> { name = "op-2" } | rate() by (name)`

// The run of the corpus the sentinel seeds: from four hours before the request
// window to four hours after it, past the maximum trace duration on both sides.
const (
	recursiveCostFirstTrace = 607_143
	recursiveCostTraces     = 53_571
)

// recursiveCostReference is v1.25.0's statement for the request
// (engine.DryRunSQL, arguments written in).
const recursiveCostReference = "testdata/recursive_structural_metrics_v1.25.0.sql"

// recursiveCostPeakHeadroom is how much more memory than v1.25.0's measured
// peak the statement may take, in percent: one statement's peak moves by a
// few percent from run to run, and a walk of the widened window's traces
// takes more than twice v1.25.0's.
const recursiveCostPeakHeadroom = 25

func TestRecursiveStructuralMetricsCost_ChDB(t *testing.T) {
	sess := directCostSession(t, recursiveCostFirstTrace, recursiveCostTraces)
	reference, err := os.ReadFile(recursiveCostReference)
	if err != nil {
		t.Fatalf("read v1.25.0's statement: %v", err)
	}
	before := strings.TrimSpace(string(reference))
	after := directCostStatement(t, recursiveCostQuery)

	peak := directCostPeak(t, sess, before)
	budget := peak + peak*recursiveCostPeakHeadroom/100
	want := recursiveCostAnswer(t, sess, before, budget)
	if len(want) == 0 {
		t.Fatal("v1.25.0's statement answers with no sample")
	}
	if got := recursiveCostAnswer(t, sess, after, budget); !slices.Equal(got, want) {
		t.Errorf("the statement answers %v, v1.25.0's %v", got, want)
	}

	t.Logf("peak memory: v1.25.0 %d MiB, now %d MiB", peak>>20, directCostPeak(t, sess, after)>>20)
}

// recursiveCostAnswer is the samples statement answers with under a peak
// memory of bytes, one line each, in order.
func recursiveCostAnswer(t *testing.T, sess *chdb.Session, statement string, bytes int64) []string {
	t.Helper()
	out, err := directCostRun(sess, statement+directCostMemorySettings(bytes))
	if err != nil {
		t.Fatalf("answer within %d bytes: %.300v", bytes, err)
	}
	var answer struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		t.Fatalf("decode the answer %.300q: %v", out, err)
	}
	samples := make([]string, len(answer.Data))
	for i, row := range answer.Data {
		samples[i] = strings.Join(strings.Fields(string(row)), "")
	}
	slices.Sort(samples)
	return samples
}
