package latencygate

import (
	"maps"
	"net/http"
	"strconv"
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
// than the merge base, or either build left a statement unfinished, and is
// reported without failing it when both ran the same ones to the end.
func TestShapeResult_OnlyAChangedStatementFailsTheGate(t *testing.T) {
	other := gateStatement.asking("SELECT count() FROM otel_logs")
	short := measured(noisyHeadCPU, gateStatement)
	short[gateWarmup].sent = nil
	stoppedReading := gateStatement.stopped(chproto.ErrQueryWasCancelledByClient)
	for _, tc := range []struct {
		name                    string
		mergeBase, head         []run
		wantSameWork, wantFails bool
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
		{"a statement only the head reads to the end", measured(noisyBaseCPU, stoppedReading), measured(noisyHeadCPU, gateStatement), false, true},
		{"a statement only the merge base reads to the end", measured(noisyBaseCPU, gateStatement), measured(noisyHeadCPU, stoppedReading), false, true},
		{"a statement neither reads to the end", measured(noisyBaseCPU, stoppedReading), measured(noisyHeadCPU, stoppedReading), false, true},
		{"an answer over a statement out of memory", measured(noisyBaseCPU, gateStatement), measured(noisyHeadCPU, gateStatement.stopped(chproto.ErrMemoryLimitExceeded)), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := shapeResult(Shape{ID: "logql/x", Source: SourceFixture}, "26.8", tc.mergeBase, tc.mergeBase, tc.head, roundsComplete)
			if got.MergeBase.Verdict != VerdictRegressed || got.MergeBase.CPU.Change <= GateRule.Floor {
				t.Fatalf("against the merge base %+v, want the regression reported", got.MergeBase)
			}
			if got.MergeBase.SameWork != tc.wantSameWork || got.Fails != tc.wantFails {
				t.Errorf("same work %v and fails %v, want %v and %v", got.MergeBase.SameWork, got.Fails, tc.wantSameWork, tc.wantFails)
			}
		})
	}
}

// refusedWith is a build that answers every timed round but the last over
// finished, then refuses the request over sent.
func refusedWith(status int, finished, sent []statement) []run {
	rs := measured(noisyBaseCPU, finished...)
	rs[len(rs)-1].status, rs[len(rs)-1].sent = status, sent
	return rs
}

// TestShapeResult_ANewRefusalOfTheSameStatements pins which refusals the merge
// base does not give are ClickHouse's noise: the ones over the merge base's
// own statements, finished there, where ClickHouse stopped one at its memory
// or time limit. One the head raised over finished statements, by giving up on
// one (394, 735, 236 or 210, whichever ClickHouse logs), or through a guard in
// the SQL (395) fails the gate.
func TestShapeResult_ANewRefusalOfTheSameStatements(t *testing.T) {
	other := gateStatement.asking("SELECT 1 FROM otel_logs")
	one, two := []statement{gateStatement}, []statement{gateStatement, other}
	outOfMemory := gateStatement.stopped(chproto.ErrMemoryLimitExceeded)
	for _, tc := range []struct {
		name            string
		mergeBase, head []statement
		fails           bool
	}{
		{"out of memory (241)", one, []statement{outOfMemory}, false},
		{"out of time (159)", one, []statement{gateStatement.stopped(chproto.ErrTimeoutExceeded)}, false},
		{"out of memory, the other statement given up on", two, []statement{outOfMemory, other.stopped(chproto.ErrQueryWasCancelledByClient)}, false},
		{"another statement out of memory", one, []statement{other.stopped(chproto.ErrMemoryLimitExceeded)}, true},
		{"out of memory where the merge base did not finish", []statement{gateStatement.stopped(chproto.ErrQueryWasCancelledByClient)}, []statement{outOfMemory}, true},
		{"a finished statement", one, one, true},
		{"the head's cancellation (394)", one, []statement{gateStatement.stopped(chproto.ErrQueryWasCancelled)}, true},
		{"the head's cancellation (735)", one, []statement{gateStatement.stopped(chproto.ErrQueryWasCancelledByClient)}, true},
		{"the head's dropped connection (236)", one, []statement{gateStatement.stopped(chproto.ErrAborted)}, true},
		{"the head's dropped connection (210)", one, []statement{gateStatement.stopped(chproto.ErrNetworkError)}, true},
		{"a guard in the SQL (395)", one, []statement{gateStatement.stopped(chproto.ErrFunctionThrowIfValueIsNonZero)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mergeBase := measured(noisyBaseCPU, tc.mergeBase...)
			head := refusedWith(http.StatusUnprocessableEntity, tc.mergeBase, tc.head)
			got := shapeResult(Shape{ID: "logql/x", Source: SourceFixture}, "26.8", mergeBase, mergeBase, head, roundsRefused)
			if got.MergeBase.Verdict != VerdictNewRefusal || got.Fails != tc.fails {
				t.Errorf("against the merge base %q, fails %v; want %q, fails %v", got.MergeBase.Verdict, got.Fails, VerdictNewRefusal, tc.fails)
			}
		})
	}
}

// TestShapeResult_AChangedRefusalFailsTheGate pins that a refusal the head
// answers with another status than the merge base fails the gate however
// ClickHouse ended their statement: both builds refuse, so the status is
// cerberus's own answer.
func TestShapeResult_AChangedRefusalFailsTheGate(t *testing.T) {
	for _, code := range []chproto.Error{
		0,
		chproto.ErrFunctionThrowIfValueIsNonZero,
		chproto.ErrMemoryLimitExceeded,
		chproto.ErrTimeoutExceeded,
		chproto.ErrQueryWasCancelled,
	} {
		t.Run(strconv.Itoa(int(code)), func(t *testing.T) {
			sent := []statement{gateStatement.stopped(code)}
			mergeBase := []run{{status: http.StatusUnprocessableEntity, sent: sent}}
			head := []run{{status: http.StatusInternalServerError, sent: sent}}
			got := shapeResult(Shape{ID: "promql/x", Source: SourceFixture}, "26.8", mergeBase, mergeBase, head, roundsRefused)
			if got.MergeBase.Verdict != VerdictRefusalChanged || !got.Fails {
				t.Errorf("against the merge base %q, fails %v; want %q, fails true", got.MergeBase.Verdict, got.Fails, VerdictRefusalChanged)
			}
		})
	}
}
