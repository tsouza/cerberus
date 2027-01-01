//go:build chdb

// Sentinel: the choice of a structural search's traces outside its request
// window (chplan.ChosenTraces.Rest) walks the traces that overlap the window,
// once.
//
// A search whose window leaves places free sends it, so a relation that
// matches seldom always does. The relation's operands read the window widened
// by the maximum trace duration, three hours of spans for a one-hour search.
// Walked from every trace of those hours the choice takes past twice the
// ranking's memory, and a scalar holding the walk, evaluated by ClickHouse at
// every reference, reads its spans twice. A direct relation has no walk to
// start, and finding the overlapping traces first costs it more than its pairs.
package perf

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/chdb-io/chdb-go/chdb"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/traceql"
	"github.com/tsouza/cerberus/test/perf/profile"
)

// complementCostQuery relates spans the corpus nests the other way round, so
// no trace answers it and the window leaves every place free.
const complementCostQuery = `{ name = "op-2" } >> { name = "op-0" }`

// complementCostPeakPercent is the most memory the choice may take, in
// percent of what the ranking of the same relation over the request window
// takes: it walks the same traces, over three times the spans.
const complementCostPeakPercent = 170

// complementCostRowsPercent is the most rows the choice may read, in percent
// of one read of its complement: one read more of the operand and of the
// traces' extents, where a second walk takes it to 200.
const complementCostRowsPercent = 150

func TestStructuralComplementCost_ChDB(t *testing.T) {
	sess := directCostSession(t, recursiveCostFirstTrace, recursiveCostTraces)
	choice := complementCostChoice(t, complementCostQuery)
	rest := choice.Rest(nil)
	ranking, complement, chosen := complementCostStatement(t, choice.Ranked()),
		complementCostStatement(t, rest.Complement), complementCostStatement(t, rest)

	rankingPeak, chosenPeak := directCostPeak(t, sess, ranking), directCostPeak(t, sess, chosen)
	once, read := complementCostRows(t, sess, complement), complementCostRows(t, sess, chosen)
	t.Logf("peak memory: ranking %d MiB, choice %d MiB; rows: one read of the complement %d, choice %d",
		rankingPeak>>20, chosenPeak>>20, once, read)
	if chosenPeak*100 > rankingPeak*complementCostPeakPercent {
		t.Errorf("the choice takes %d bytes, past %d%% of the ranking's %d", chosenPeak, complementCostPeakPercent, rankingPeak)
	}
	if read*100 > once*complementCostRowsPercent {
		t.Errorf("the choice reads %d rows, past %d%% of one read of its complement, %d", read, complementCostRowsPercent, once)
	}
}

// directComplementQuery is a direct relation whose left operand matches no
// span, beside one that matches a third of the corpus.
const directComplementQuery = `{ name = "nothing" } > { kind = server }`

// directComplementPeakPercent is the most memory the choice of a direct
// relation that matches nothing may take, in percent of what the ranking of
// the same relation over the request window takes.
const directComplementPeakPercent = 200

// TestDirectComplementCost_ChDB pins that the choice of a direct relation's
// traces outside its window starts from the spans it pairs. One that groups
// the extents of every trace its answer operand matches first reads and holds
// every trace of three hours to answer with none.
func TestDirectComplementCost_ChDB(t *testing.T) {
	sess := directCostSession(t, recursiveCostFirstTrace, recursiveCostTraces)
	choice := complementCostChoice(t, directComplementQuery)
	ranking, chosen := complementCostStatement(t, choice.Ranked()), complementCostStatement(t, choice.Rest(nil))
	rankingPeak, chosenPeak := directCostPeak(t, sess, ranking), directCostPeak(t, sess, chosen)
	t.Logf("peak memory: ranking %d KiB, choice %d KiB; rows: ranking %d, choice %d",
		rankingPeak>>10, chosenPeak>>10, complementCostRows(t, sess, ranking), complementCostRows(t, sess, chosen))
	if chosenPeak*100 > rankingPeak*directComplementPeakPercent {
		t.Errorf("the choice takes %d bytes, past %d%% of the ranking's %d", chosenPeak, directComplementPeakPercent, rankingPeak)
	}
}

// complementCostChoice is the choice of the traces query answers with over
// the request window of the direct sentinel.
func complementCostChoice(t *testing.T, query string) *chplan.ChosenTraces {
	t.Helper()
	s := schema.DefaultOTelTraces()
	start := time.Unix(directCostStartUnix, 0).UTC()
	ctx := tempo.ExplainContext(context.Background(), start, start.Add(directCostWindow), directCostLimit)
	lang := tempo.NewExplainLang(s, time.Minute)
	plan, _, err := lang.Parse(ctx, query)
	if err != nil {
		t.Fatalf("lower the search: %v", err)
	}
	drained, _, err := lang.Parse(traceql.WithSearchDrain(ctx), query)
	if err != nil {
		t.Fatalf("lower its drain: %v", err)
	}
	source, ok := tempo.ChosenTracesSource(ctx, plan, drained, s, directCostLimit)
	if !ok {
		t.Fatal("the search does not drain its traces")
	}
	var choice *chplan.ChosenTraces
	chplan.WalkDeep(source, func(n chplan.Node) bool {
		if c, ok := n.(*chplan.ChosenTraces); ok {
			choice = c
		}
		return choice == nil
	})
	if choice == nil || choice.Rank == nil || choice.Complement == nil {
		t.Fatalf("the search chooses its traces with %+v, want a ranking and a complement", choice)
	}
	return choice
}

func complementCostStatement(t *testing.T, plan chplan.Node) string {
	t.Helper()
	ctx := chsql.WithSpansTable(context.Background(), schema.DefaultOTelTraces().SpansTable)
	sql, args, err := chsql.Emit(ctx, plan)
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	return profile.InlineArgs(sql, args)
}

// complementCostRows is the number of rows statement reads, its granule
// filters computed afresh.
func complementCostRows(t *testing.T, sess *chdb.Session, statement string) uint64 {
	t.Helper()
	out, err := directCostRun(sess, statement+" SETTINGS use_query_condition_cache = 0")
	if err != nil {
		t.Fatalf("run: %.300v", err)
	}
	var answer struct {
		Statistics struct {
			RowsRead uint64 `json:"rows_read"`
		} `json:"statistics"`
	}
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return answer.Statistics.RowsRead
}
