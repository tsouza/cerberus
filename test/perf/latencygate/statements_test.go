package latencygate

import (
	"maps"
	"net/http"
	"testing"

	chproto "github.com/ClickHouse/ch-go/proto"
)

// The keep_on_aggregation shape that failed #4968 on noise: its CPU on the
// merge base and on the head, in microseconds, past the floor.
const (
	noisyBaseCPU = 6780
	noisyHeadCPU = 7770
)

var gateStatement = statement{
	query:    "SELECT count() FROM otel_logs WHERE ServiceName = 'api'",
	settings: map[string]string{"max_memory_usage": "1073741824", "enable_reads_from_query_cache": "0"},
}

// with is s under one more, or one changed, setting.
func (s statement) with(setting, value string) statement {
	s.settings = maps.Clone(s.settings)
	s.settings[setting] = value
	return s
}

// asking is s with another text.
func (s statement) asking(query string) statement {
	s.query = query
	return s
}

// stopped is s ended with exception code.
func (s statement) stopped(code chproto.Error) statement {
	s.exceptionCode = int32(code)
	return s
}

// measured is a build's rounds, each answered at cpu after sending sent.
func measured(cpu float64, sent ...statement) []run {
	rs := make([]run, gateWarmup+gatePairs)
	for i := range rs {
		rs[i] = run{status: http.StatusOK, cpuMicros: cpu, peakBytes: 1 << 20, sent: sent}
	}
	return rs
}

// TestShapeResult_OnlyAChangedStatementFailsTheGate pins that a cost past its
// bar fails the gate when the head sends another statement or another setting
// than the merge base, and is reported without failing it when it sends the
// same ones.
func TestShapeResult_OnlyAChangedStatementFailsTheGate(t *testing.T) {
	other := gateStatement.asking("SELECT count() FROM otel_logs")
	short := measured(noisyHeadCPU, gateStatement)
	short[gateWarmup].sent = nil
	for _, tc := range []struct {
		name                string
		mergeBase, head     []run
		wantSame, wantFails bool
	}{
		{"the same statement and settings", measured(noisyBaseCPU, gateStatement), measured(noisyHeadCPU, gateStatement), true, false},
		{"the same statements in another order", measured(noisyBaseCPU, gateStatement, other), measured(noisyHeadCPU, other, gateStatement), true, false},
		{"another statement", measured(noisyBaseCPU, gateStatement), measured(noisyHeadCPU, other), false, true},
		{"a changed setting", measured(noisyBaseCPU, gateStatement), measured(noisyHeadCPU, gateStatement.with("max_memory_usage", "0")), false, true},
		{"one more setting", measured(noisyBaseCPU, gateStatement), measured(noisyHeadCPU, gateStatement.with("max_threads", "1")), false, true},
		{"a statement sent twice", measured(noisyBaseCPU, gateStatement, other), measured(noisyHeadCPU, gateStatement, gateStatement), false, true},
		{"one more statement", measured(noisyBaseCPU, gateStatement), measured(noisyHeadCPU, gateStatement, gateStatement), false, true},
		{"a run the query log is short of", measured(noisyBaseCPU, gateStatement), short, false, true},
		{"no statement logged", measured(noisyBaseCPU), measured(noisyHeadCPU), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := shapeResult(Shape{ID: "logql/x", Source: SourceFixture}, "26.8", tc.mergeBase, tc.mergeBase, tc.head, roundsComplete)
			if got.MergeBase.Verdict != VerdictRegressed || got.MergeBase.CPU.Change <= GateRule.Floor {
				t.Fatalf("against the merge base %+v, want the regression reported", got.MergeBase)
			}
			if got.MergeBase.SameStatements != tc.wantSame || got.Fails != tc.wantFails {
				t.Errorf("same statements %v and fails %v, want %v and %v", got.MergeBase.SameStatements, got.Fails, tc.wantSame, tc.wantFails)
			}
		})
	}
}

// TestShapeResult_AnUnchangedStatementsRefusal pins which refusals of the
// merge base's own statements are ClickHouse's noise: the ones where
// ClickHouse stopped a statement. A refusal the head raised itself, or by
// cancelling its own statement, fails the gate.
func TestShapeResult_AnUnchangedStatementsRefusal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sent  statement
		fails bool
	}{
		{"ClickHouse out of memory", gateStatement.stopped(chproto.ErrMemoryLimitExceeded), false},
		{"another statement out of memory", gateStatement.asking("SELECT 1 FROM otel_logs").stopped(chproto.ErrMemoryLimitExceeded), true},
		{"the head's refusal of a finished statement", gateStatement, true},
		{"the head's cancellation", gateStatement.stopped(chproto.ErrQueryWasCancelled), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refused := run{status: http.StatusUnprocessableEntity, sent: []statement{tc.sent}}
			got := shapeResult(Shape{ID: "logql/x", Source: SourceFixture}, "26.8",
				measured(noisyBaseCPU, gateStatement), measured(noisyBaseCPU, gateStatement), append(measured(noisyBaseCPU, gateStatement), refused), roundsRefused)
			if got.MergeBase.Verdict != VerdictNewRefusal || got.Fails != tc.fails {
				t.Errorf("against the merge base %q, fails %v; want %q, fails %v", got.MergeBase.Verdict, got.Fails, VerdictNewRefusal, tc.fails)
			}
		})
	}
}
