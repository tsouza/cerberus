package latencygate

import (
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tsouza/cerberus/test/perf/nightly"
)

// The measurement: every shape is run in gateWarmup + gatePairs adjacent
// rounds of one request per build, the builds in one order and then in the
// reverse one, and the first gateWarmup rounds are discarded, so no build's
// first request (a cold plan cache, cold marks) counts. Any two builds are
// then a pair in every round, each going first in alternate rounds: an even
// gatePairs puts each first in as many timed pairs as the other.
const (
	gatePairs  = 8
	gateWarmup = 1
)

// buildQueryTimeout is the per-query cap both builds run with
// (CERBERUS_QUERY_TIMEOUT, stamped on ClickHouse as max_execution_time): a
// statement past it is refused by the build itself.
const buildQueryTimeout = 2 * time.Minute

// requestTimeoutMargin is how long past buildQueryTimeout the harness waits
// for a build's answer: long enough for a build to report its own timeout,
// so a statement the server stopped is read as the build's refusal, never
// raced by the harness's own.
const requestTimeoutMargin = 30 * time.Second

// requestTimeout bounds one request.
const requestTimeout = buildQueryTimeout + requestTimeoutMargin

// queryLogReadAllowance is how long the query-log read after a shape's last
// pair, and the report's write, are allowed.
const queryLogReadAllowance = time.Minute

// gateBuilds is how many builds a round runs: the previous release, the
// merge base and the head.
const gateBuilds = 3

// reportReserve is how much of the go test deadline the measurement leaves
// unused: no round starts after it, so a slice whose shapes slowed down still
// writes the report of every shape it measured whole, and names the rest. It
// covers one round at the request timeout and the query-log read after it.
const reportReserve = gateBuilds*requestTimeout + queryLogReadAllowance

// gateDatabase is the database the dataset lives in and both builds read.
const gateDatabase = "latency_gate"

// The ClickHouse users the builds connect as, so each statement in the query
// log names the build that sent it.
const (
	baseUser      = "latency_gate_base"
	mergeBaseUser = "latency_gate_merge_base"
	headUser      = "latency_gate_head"
	gatePassword  = "latency_gate" //nolint:gosec // G101: the password of a user on the gate's own throwaway test container, not a credential.
	adminUser     = "cerberus"
)

// buildEnv is the environment a build runs with, besides the harness's own:
// the gate's database on ClickHouse at chAddr as user, served on httpAddr,
// with every statement capped at buildQueryTimeout.
func buildEnv(chAddr, user, password, httpAddr string) []string {
	return []string{
		"CERBERUS_CH_ADDR=" + chAddr,
		"CERBERUS_CH_DATABASE=" + gateDatabase,
		"CERBERUS_CH_USERNAME=" + user,
		"CERBERUS_CH_PASSWORD=" + password,
		"CERBERUS_HTTP_ADDR=" + httpAddr,
		"CERBERUS_QUERY_TIMEOUT=" + buildQueryTimeout.String(),
		"CERBERUS_LOG_LEVEL=error",
	}
}

// run is one request a build answered.
type run struct {
	status     int
	body       string
	start, end time.Time
	// sent is the statements ClickHouse logged for the request.
	sent      []statement
	cpuMicros float64
	peakBytes float64
	readRows  float64
	readBytes float64
	// planningMicros is the statements' time in each of
	// nightly.PlanningPhases, in that order.
	planningMicros []float64
}

// refused reports whether the build answered with anything but success; a
// request the harness gave up on is recorded as a 504.
func (r run) refused() bool {
	return r.status < http.StatusOK || r.status >= http.StatusMultipleChoices
}

// wall is how long the request took.
func (r run) wall() time.Duration { return r.end.Sub(r.start) }

// roundsOutcome is how a shape's rounds ended.
type roundsOutcome int

const (
	// roundsComplete: every round ran, and the head answered every request.
	// A base that refused was not asked again (measureRounds).
	roundsComplete roundsOutcome = iota
	// roundsRefused: the head refused a request (or timed out), or every
	// base did, and no round ran after that one: every comparison is a
	// refusal, which more rounds cannot change.
	roundsRefused
	// roundsOutOfTime: the next round could have run past stopAt, so the
	// shape is left unmeasured.
	roundsOutOfTime
)

// measureRounds runs warmup + rounds rounds of one request per build, the
// builds in order in even rounds and in reverse order in odd ones. The last
// build is the head, which every other one, a base, is compared with. A base
// that refuses a request (or times out) is not asked again: its comparison
// is a refusal, which more rounds cannot change, and each further request
// could cost a timeout, while the other bases' comparisons go on. The rounds
// stop after the head refuses, once no base answers, and before any round
// that would start after stopAt (the zero time: never). It returns every run
// of each build, warm-up included, in order: runs[b] is builds[b]'s.
func measureRounds(warmup, rounds int, stopAt time.Time, now func() time.Time, builds []func() run) (runs [][]run, outcome roundsOutcome) {
	runs = make([][]run, len(builds))
	head := len(builds) - 1
	refused := make([]bool, len(builds))
	for i := range warmup + rounds {
		if !stopAt.IsZero() && now().After(stopAt) {
			return runs, roundsOutOfTime
		}
		for k := range builds {
			b := k
			if i%2 == 1 {
				b = head - k
			}
			if refused[b] {
				continue
			}
			r := builds[b]()
			runs[b] = append(runs[b], r)
			refused[b] = r.refused()
		}
		if refused[head] || !slices.Contains(refused[:head], false) {
			return runs, roundsRefused
		}
	}
	return runs, roundsComplete
}

// wallChange is the median paired wall-time ratio, head over base, minus
// one.
func wallChange(baseRuns, headRuns []run) float64 {
	ratios := make([]float64, len(baseRuns))
	for i := range baseRuns {
		ratios[i] = float64(headRuns[i].wall()) / float64(max(baseRuns[i].wall(), 1))
	}
	return median(ratios) - 1
}

// refusalExcerpt is how much of a refused request's body the report keeps.
const refusalExcerpt = 300

// field is one measurement of every run.
func field(runs []run, f func(run) float64) []float64 {
	out := make([]float64, len(runs))
	for i, r := range runs {
		out[i] = f(r)
	}
	return out
}

// summarise reduces one side's runs to their medians.
func summarise(runs []run) Side {
	s := Side{Status: runs[0].status}
	for _, r := range runs {
		if r.refused() && !s.Refused {
			s.Refused, s.Status = true, r.status
			s.Error = strings.TrimSpace(r.body)
			if len(s.Error) > refusalExcerpt {
				s.Error = s.Error[:refusalExcerpt]
			}
		}
	}
	s.Statements = int(median(field(runs, func(r run) float64 { return float64(len(r.sent)) })))
	s.CPUMicros = median(field(runs, func(r run) float64 { return r.cpuMicros }))
	s.PeakBytes = median(field(runs, func(r run) float64 { return r.peakBytes }))
	s.ReadRows = median(field(runs, func(r run) float64 { return r.readRows }))
	s.ReadBytes = median(field(runs, func(r run) float64 { return r.readBytes }))
	s.WallMillis = median(field(runs, func(r run) float64 { return float64(r.wall().Microseconds()) / 1e3 }))
	s.PlanningMicros = planningPhases(runs)
	return s
}

// planningPhases is the runs' median time in each planning phase, or nil
// when the server recorded none: ClickHouse has the phases' ProfileEvents
// from 26.7 on.
func planningPhases(runs []run) map[string]float64 {
	phases := make(map[string]float64, len(nightly.PlanningPhases))
	recorded := false
	for i, phase := range nightly.PlanningPhases {
		phases[phase] = median(field(runs, func(r run) float64 {
			if len(r.planningMicros) == 0 {
				return 0
			}
			return r.planningMicros[i]
		}))
		recorded = recorded || phases[phase] > 0
	}
	if !recorded {
		return nil
	}
	return phases
}

// compare is the head's runs against one base's, warm-up included. When
// either build refused any of them, it is that refusal, with each side
// summarised over every run it made and its cost not judged. Otherwise each
// metric of the timed runs is judged, with the shape's noise bars on line.
// Either way it carries whether the runs it read sent the same statements.
func compare(shape Shape, line string, base, head []run) Comparison {
	unjudged := Judgment{Verdict: VerdictUnjudged}
	if slices.ContainsFunc(base, run.refused) || slices.ContainsFunc(head, run.refused) {
		baseSide := summarise(base)
		return Comparison{
			Verdict:        ShapeVerdict(baseSide, summarise(head), unjudged, unjudged),
			CPU:            unjudged,
			Memory:         unjudged,
			Base:           baseSide,
			SameStatements: sameStatements(base, head),
		}
	}
	base, head = base[gateWarmup:], head[gateWarmup:]
	bars := GateNoiseBars()
	cpu := Judge(field(base, func(r run) float64 { return r.cpuMicros }), field(head, func(r run) float64 { return r.cpuMicros }),
		shape.ID+"/cpu", GateRule, bars.For(line, shape.ID, MetricCPU))
	memory := Judge(field(base, func(r run) float64 { return r.peakBytes }), field(head, func(r run) float64 { return r.peakBytes }),
		shape.ID+"/memory", GateRule, bars.For(line, shape.ID, MetricMemory))
	baseSide := summarise(base)
	return Comparison{
		Verdict:        ShapeVerdict(baseSide, summarise(head), cpu, memory),
		CPU:            cpu,
		Memory:         memory,
		Base:           baseSide,
		WallChange:     wallChange(base, head),
		SameStatements: sameStatements(base, head),
	}
}

// fails reports whether the head's comparison with the merge base fails the
// gate: its verdict fails (Failing), and the head sent ClickHouse something
// else than the merge base did. The gate judges what ClickHouse spends, and
// the same statements under the same settings differ there only by noise. A
// refusal is ClickHouse's noise only when ClickHouse stopped one of the
// head's statements: one the head raised itself, over statements that ran to
// the end, is the head's own change.
func fails(c Comparison, head []run) bool {
	if !Failing(c.Verdict) {
		return false
	}
	if !c.SameStatements {
		return true
	}
	last := head[len(head)-1]
	return last.refused() && !slices.ContainsFunc(last.sent, statement.stoppedByClickHouse)
}

// shapeResult is a measured shape's result on ClickHouse line from its runs
// on the previous release, the merge base and the head, warm-up included,
// and how its rounds ended.
func shapeResult(shape Shape, line string, release, mergeBase, head []run, outcome roundsOutcome) ShapeResult {
	gate := compare(shape, line, mergeBase, head)
	result := ShapeResult{
		ID:         shape.ID,
		Source:     shape.Source,
		Comparison: compare(shape, line, release, head),
		MergeBase:  &gate,
		Fails:      fails(gate, head),
	}
	if outcome == roundsRefused {
		result.Head = summarise(head)
		result.StoppedAtPair = max(len(release), len(mergeBase), len(head))
		return result
	}
	result.Head = summarise(head[gateWarmup:])
	return result
}
