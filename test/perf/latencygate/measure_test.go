package latencygate

import (
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"
)

// scriptedBuild is one build's side of measureRounds: its n-th request
// answers statuses[n] (200 past the end) and is logged under name.
func scriptedBuild(name string, statuses []int, log *[]string) func() run {
	n := 0
	return func() run {
		status := http.StatusOK
		if n < len(statuses) {
			status = statuses[n]
		}
		n++
		*log = append(*log, name)
		return run{status: status}
	}
}

// threeBuilds is the release, the merge base and the head, scripted.
func threeBuilds(release, mergeBase, head []int, log *[]string) []func() run {
	return []func() run{scriptedBuild("release", release, log), scriptedBuild("merge-base", mergeBase, log), scriptedBuild("head", head, log)}
}

func TestMeasureRounds_RunsEveryRoundForwardThenReversed(t *testing.T) {
	var log []string
	runs, outcome := measureRounds(1, 2, time.Time{}, time.Now, threeBuilds(nil, nil, nil, &log))
	if outcome != roundsComplete || len(runs[0]) != 3 || len(runs[1]) != 3 || len(runs[2]) != 3 {
		t.Fatalf("outcome %v with %d/%d/%d runs, want complete with 3 each", outcome, len(runs[0]), len(runs[1]), len(runs[2]))
	}
	want := []string{
		"release", "merge-base", "head",
		"head", "merge-base", "release",
		"release", "merge-base", "head",
	}
	if !slices.Equal(log, want) {
		t.Errorf("request order %v, want %v", log, want)
	}
}

// TestMeasureRounds_TwoBuildsAlternateWhoGoesFirst pins that any two builds
// are a pair in every round, each going first in alternate rounds.
func TestMeasureRounds_TwoBuildsAlternateWhoGoesFirst(t *testing.T) {
	var log []string
	measureRounds(1, 2, time.Time{}, time.Now, []func() run{scriptedBuild("base", nil, &log), scriptedBuild("head", nil, &log)})
	if want := []string{"base", "head", "head", "base", "base", "head"}; !slices.Equal(log, want) {
		t.Errorf("request order %v, want %v", log, want)
	}
}

// TestMeasureRounds_StopsAtTheHeadsRefusal pins that a shape the head
// refuses, or times out on, runs no round after that one: each further round
// could cost a request timeout per build and cannot change a refusal
// verdict. A base's refusal stops only that base.
func TestMeasureRounds_StopsAtTheHeadsRefusal(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		release, mergeBase, head []int
		want                     roundsOutcome
		wantRuns                 [3]int
	}{
		{"the head times out in the third round", nil, nil, []int{200, 200, http.StatusGatewayTimeout}, roundsRefused, [3]int{3, 3, 3}},
		{"the release refuses in the warm-up round", []int{http.StatusUnprocessableEntity}, nil, nil, roundsComplete, [3]int{1, gateWarmup + gatePairs, gateWarmup + gatePairs}},
		{"both bases refuse in the second round", []int{200, 422}, []int{200, 422}, nil, roundsRefused, [3]int{2, 2, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log []string
			runs, outcome := measureRounds(gateWarmup, gatePairs, time.Time{}, time.Now, threeBuilds(tc.release, tc.mergeBase, tc.head, &log))
			got := [3]int{len(runs[0]), len(runs[1]), len(runs[2])}
			if outcome != tc.want || got != tc.wantRuns {
				t.Fatalf("outcome %v with runs %v, want %v with %v", outcome, got, tc.want, tc.wantRuns)
			}
		})
	}
}

// TestMeasureRounds_NoRoundStartsPastStopAt pins the deadline check inside a
// shape: a round that would start past stopAt leaves the shape unmeasured.
func TestMeasureRounds_NoRoundStartsPastStopAt(t *testing.T) {
	start := time.Unix(0, 0)
	clock := start
	now := func() time.Time { return clock }
	var log []string
	builds := threeBuilds(nil, nil, nil, &log)
	for i, b := range builds {
		builds[i] = func() run {
			clock = clock.Add(time.Minute)
			return b()
		}
	}
	// Each round takes three minutes: the third would start at 6m, past 5m.
	_, outcome := measureRounds(gateWarmup, gatePairs, start.Add(5*time.Minute), now, builds)
	if outcome != roundsOutOfTime || len(log) != 6 {
		t.Fatalf("outcome %v after %d requests, want out of time after 2 rounds", outcome, len(log))
	}
}

func TestShapeResult_ARefusalIsTheVerdictOfEveryComparisonItTouches(t *testing.T) {
	ok, timedOut := run{status: http.StatusOK}, run{status: http.StatusGatewayTimeout, body: "context deadline exceeded"}
	got := shapeResult(Shape{ID: "promql/x", Source: SourceFixture}, "26.8", []run{ok, ok, ok}, []run{ok, ok, ok}, []run{ok, ok, timedOut}, roundsRefused)
	if got.Verdict != VerdictNewRefusal || got.MergeBase.Verdict != VerdictNewRefusal || !got.Fails || got.StoppedAtPair != 3 ||
		got.CPU.Verdict != VerdictUnjudged || got.MergeBase.Memory.Verdict != VerdictUnjudged {
		t.Errorf("result %+v, want a new refusal against both bases, failing, stopped at round 3, its cost unjudged", got)
	}
	if !got.Head.Refused || got.Head.Status != http.StatusGatewayTimeout || got.Head.Error != "context deadline exceeded" {
		t.Errorf("head side %+v, want the 504 and its body", got.Head)
	}
}

// TestShapeResult_AReleaseRefusalLeavesTheGateJudged pins that a shape the
// previous release refuses is still judged against the merge base: the
// release's refusal is the reporting verdict, not the gate's.
func TestShapeResult_AReleaseRefusalLeavesTheGateJudged(t *testing.T) {
	refused := run{status: http.StatusUnprocessableEntity, body: "too many samples"}
	answers := func(cpu float64) []run {
		rs := make([]run, gateWarmup+gatePairs)
		for i := range rs {
			rs[i] = run{status: http.StatusOK, cpuMicros: cpu, peakBytes: 1 << 20}
		}
		return rs
	}
	got := shapeResult(Shape{ID: "promql/x", Source: SourceFixture}, "26.8", []run{refused}, answers(1000), answers(2000), roundsComplete)
	if got.Verdict != VerdictRefusalLifted {
		t.Errorf("verdict against the release %q, want %q", got.Verdict, VerdictRefusalLifted)
	}
	if got.MergeBase.Verdict != VerdictRegressed || !got.Fails {
		t.Errorf("against the merge base %+v, want a failing regression", got.MergeBase)
	}
}

// TestRequestTimeout_OutlastsTheBuildsQueryTimeout pins that the harness
// waits for a build past the query timeout the build runs with: a statement
// the build stops at its cap is the build's own refusal, never raced by a
// harness-side 504 that would read as a changed refusal.
func TestRequestTimeout_OutlastsTheBuildsQueryTimeout(t *testing.T) {
	env := buildEnv("ch:9000", baseUser, gatePassword, "127.0.0.1:1")
	if !slices.Contains(env, "CERBERUS_QUERY_TIMEOUT="+buildQueryTimeout.String()) {
		t.Errorf("the builds' environment %v does not pin CERBERUS_QUERY_TIMEOUT to %v", env, buildQueryTimeout)
	}
	if requestTimeout <= buildQueryTimeout {
		t.Errorf("requestTimeout %v is not past the builds' query timeout %v", requestTimeout, buildQueryTimeout)
	}
	if reportReserve < gateBuilds*requestTimeout {
		t.Errorf("reportReserve %v does not cover one round at the request timeout (%v)", reportReserve, gateBuilds*requestTimeout)
	}
}

func TestWallChange_IsTheMedianPairedRatio(t *testing.T) {
	at := func(d time.Duration) run { return run{start: time.Unix(0, 0), end: time.Unix(0, 0).Add(d)} }
	base := []run{at(100 * time.Millisecond), at(100 * time.Millisecond), at(100 * time.Millisecond)}
	head := []run{at(110 * time.Millisecond), at(150 * time.Millisecond), at(90 * time.Millisecond)}
	if got := wallChange(base, head); got < 0.099 || got > 0.101 {
		t.Errorf("wall change %v, want the median ratio 1.1 minus one", got)
	}
}

// TestSummarise_PlanningPhases pins that each phase is the runs' median under
// its own name, and that a server recording none reports none, not zeros.
func TestSummarise_PlanningPhases(t *testing.T) {
	got := summarise([]run{
		{status: http.StatusOK, planningMicros: []float64{1, 10, 100, 1000}},
		{status: http.StatusOK, planningMicros: []float64{3, 30, 300, 3000}},
		{status: http.StatusOK, planningMicros: []float64{2, 20, 200, 2000}},
	}).PlanningMicros
	want := map[string]float64{
		"QueryParseMicroseconds": 2, "QueryAnalysisMicroseconds": 20,
		"QueryPlanBuildMicroseconds": 200, "QueryPipelineBuildMicroseconds": 2000,
	}
	if !maps.Equal(got, want) {
		t.Errorf("phases %v, want %v", got, want)
	}
	if got := summarise([]run{{status: http.StatusOK, planningMicros: []float64{0, 0, 0, 0}}}).PlanningMicros; got != nil {
		t.Errorf("phases %v on a server that records none, want nil", got)
	}
}
