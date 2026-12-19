package latencygate

import (
	"net/http"
	"strings"
	"time"
)

// The measurement: every shape is run in gateWarmup + gatePairs adjacent
// pairs of one request per build, alternating which build goes first, and
// the first gateWarmup pairs are discarded, so neither build's first request
// (a cold plan cache, cold marks) counts. An even gatePairs puts each build
// first in as many timed pairs as the other.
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

// reportReserve is how much of the go test deadline the measurement leaves
// unused: no pair starts after it, so a slice whose shapes slowed down still
// writes the report of every shape it measured whole, and names the rest. It
// covers one pair at the request timeout and the query-log read after it.
const reportReserve = 2*requestTimeout + queryLogReadAllowance

// gateDatabase is the database the dataset lives in and both builds read.
const gateDatabase = "latency_gate"

// The ClickHouse users the two builds connect as, so each statement in the
// query log names the build that sent it.
const (
	baseUser     = "latency_gate_base"
	headUser     = "latency_gate_head"
	gatePassword = "latency_gate" //nolint:gosec // G101: the password of a user on the gate's own throwaway test container, not a credential.
	adminUser    = "cerberus"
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
	// The statements ClickHouse logged for the request.
	statements int
	cpuMicros  float64
	peakBytes  float64
	readRows   float64
	readBytes  float64
}

// refused reports whether the build answered with anything but success; a
// request the harness gave up on is recorded as a 504.
func (r run) refused() bool {
	return r.status < http.StatusOK || r.status >= http.StatusMultipleChoices
}

// wall is how long the request took.
func (r run) wall() time.Duration { return r.end.Sub(r.start) }

// pairsOutcome is how a shape's pairs ended.
type pairsOutcome int

const (
	// pairsComplete: every pair ran, and both builds answered every request.
	pairsComplete pairsOutcome = iota
	// pairsRefused: a build refused a request (or timed out), and no pair
	// ran after that one: the shape's verdict is a refusal, which more
	// pairs cannot change, and each would cost up to two request timeouts.
	pairsRefused
	// pairsOutOfTime: the next pair could have run past stopAt, so the
	// shape is left unmeasured.
	pairsOutOfTime
)

// measurePairs runs warmup + pairs adjacent pairs of one base and one head
// request, the base first in even pairs and the head first in odd ones. It
// stops after the first pair in which either build refused, and before any
// pair that starts after stopAt (the zero time: never). It returns every
// run of each build, warm-up included, in order.
func measurePairs(warmup, pairs int, stopAt time.Time, now func() time.Time, base, head func() run) (baseRuns, headRuns []run, outcome pairsOutcome) {
	for i := range warmup + pairs {
		if !stopAt.IsZero() && now().After(stopAt) {
			return baseRuns, headRuns, pairsOutOfTime
		}
		var b, h run
		if i%2 == 0 {
			b = base()
			h = head()
		} else {
			h = head()
			b = base()
		}
		baseRuns, headRuns = append(baseRuns, b), append(headRuns, h)
		if b.refused() || h.refused() {
			return baseRuns, headRuns, pairsRefused
		}
	}
	return baseRuns, headRuns, pairsComplete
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
	s.Statements = int(median(field(runs, func(r run) float64 { return float64(r.statements) })))
	s.CPUMicros = median(field(runs, func(r run) float64 { return r.cpuMicros }))
	s.PeakBytes = median(field(runs, func(r run) float64 { return r.peakBytes }))
	s.ReadRows = median(field(runs, func(r run) float64 { return r.readRows }))
	s.ReadBytes = median(field(runs, func(r run) float64 { return r.readBytes }))
	s.WallMillis = median(field(runs, func(r run) float64 { return float64(r.wall().Microseconds()) / 1e3 }))
	return s
}

// refusedResult is the result of a shape whose pairs stopped at a refusal:
// each side summarised over every run it made, the warm-up included, and a
// refusal verdict. Its cost is not judged.
func refusedResult(shape Shape, baseRuns, headRuns []run) ShapeResult {
	unjudged := Judgment{Verdict: VerdictUnjudged}
	base, head := summarise(baseRuns), summarise(headRuns)
	return ShapeResult{
		ID:            shape.ID,
		Source:        shape.Source,
		Verdict:       ShapeVerdict(base, head, unjudged, unjudged),
		CPU:           unjudged,
		Memory:        unjudged,
		Base:          base,
		Head:          head,
		StoppedAtPair: len(baseRuns),
	}
}
