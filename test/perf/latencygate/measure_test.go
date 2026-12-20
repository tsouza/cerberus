package latencygate

import (
	"net/http"
	"slices"
	"testing"
	"time"
)

// scriptedBuild is one build's side of measurePairs: its n-th request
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

func TestMeasurePairs_RunsEveryPairAlternatingOrder(t *testing.T) {
	var log []string
	baseRuns, headRuns, outcome := measurePairs(1, 4, time.Time{}, time.Now, scriptedBuild("base", nil, &log), scriptedBuild("head", nil, &log))
	if outcome != pairsComplete || len(baseRuns) != 5 || len(headRuns) != 5 {
		t.Fatalf("outcome %v with %d base and %d head runs, want complete with 5 each", outcome, len(baseRuns), len(headRuns))
	}
	want := []string{"base", "head", "head", "base", "base", "head", "head", "base", "base", "head"}
	if !slices.Equal(log, want) {
		t.Errorf("request order %v, want %v", log, want)
	}
}

// TestMeasurePairs_StopsAtTheFirstRefusal pins that a shape a build refuses,
// or times out on, runs no pair after that one: each further pair could cost
// two request timeouts and cannot change a refusal verdict.
func TestMeasurePairs_StopsAtTheFirstRefusal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		base, head []int
		pairs      int
	}{
		{"the head times out in the third pair", nil, []int{200, 200, http.StatusGatewayTimeout}, 3},
		{"the base refuses in the warm-up pair", []int{http.StatusUnprocessableEntity}, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log []string
			baseRuns, headRuns, outcome := measurePairs(gateWarmup, gatePairs, time.Time{}, time.Now,
				scriptedBuild("base", tc.base, &log), scriptedBuild("head", tc.head, &log))
			if outcome != pairsRefused || len(baseRuns) != tc.pairs || len(headRuns) != tc.pairs || len(log) != 2*tc.pairs {
				t.Fatalf("outcome %v after %d requests, want refused after %d pairs", outcome, len(log), tc.pairs)
			}
		})
	}
}

// TestMeasurePairs_NoPairStartsPastStopAt pins the deadline check inside a
// shape: a pair that would start past stopAt leaves the shape unmeasured.
func TestMeasurePairs_NoPairStartsPastStopAt(t *testing.T) {
	start := time.Unix(0, 0)
	clock := start
	now := func() time.Time { return clock }
	tick := func(f func() run) func() run {
		return func() run {
			clock = clock.Add(time.Minute)
			return f()
		}
	}
	var log []string
	// Each pair takes two minutes: the third would start at 4m, past 3m.
	_, _, outcome := measurePairs(gateWarmup, gatePairs, start.Add(3*time.Minute), now,
		tick(scriptedBuild("base", nil, &log)), tick(scriptedBuild("head", nil, &log)))
	if outcome != pairsOutOfTime || len(log) != 4 {
		t.Fatalf("outcome %v after %d requests, want out of time after 2 pairs", outcome, len(log))
	}
}

func TestRefusedResult_IsTheRefusalVerdict(t *testing.T) {
	ok, timedOut := run{status: http.StatusOK}, run{status: http.StatusGatewayTimeout, body: "context deadline exceeded"}
	got := refusedResult(Shape{ID: "promql/x", Source: SourceFixture}, []run{ok, ok, ok}, []run{ok, ok, timedOut})
	if got.Verdict != VerdictNewRefusal || got.StoppedAtPair != 3 || got.CPU.Verdict != VerdictUnjudged || got.Memory.Verdict != VerdictUnjudged {
		t.Errorf("result %+v, want a new refusal stopped at pair 3 with its cost unjudged", got)
	}
	if !got.Head.Refused || got.Head.Status != http.StatusGatewayTimeout || got.Head.Error != "context deadline exceeded" {
		t.Errorf("head side %+v, want the 504 and its body", got.Head)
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
	if reportReserve < 2*requestTimeout {
		t.Errorf("reportReserve %v does not cover one pair at the request timeout (%v)", reportReserve, 2*requestTimeout)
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
