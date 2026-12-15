package promqlanswer

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
)

// driftAssertModeEnv selects, in a child run of this test binary, the
// drifting server [TestDriftAssertsRejectAWrongDrift] expects the drift pins
// to reject.
const driftAssertModeEnv = "PROMQLANSWER_DRIFT_ASSERT_MODE"

// servedDrift is the relative drift the drifting server puts on every value:
// far past the parity oracle's comparison, so every nonzero value drifts.
const servedDrift = 1e-9

// servedDriftBound is the bound the drift pins are asked to hold servedDrift
// within.
const servedDriftBound = 2 * servedDrift

// driftingReference serves the Prometheus engine's own answer over series,
// every value scaled by 1+drift: the answer of a server whose fit is a
// different rounding of the same slope.
func driftingReference(t *testing.T, series []Series, drift float64) *httptest.Server {
	t.Helper()
	reference := OracleSeries(series)
	return Serve(t, func(mux *http.ServeMux) {
		serve := func(w http.ResponseWriter, r *http.Request, start, end time.Time, step time.Duration) {
			type point = [2]any
			type result struct {
				Metric map[string]string `json:"metric"`
				Value  *point            `json:"value,omitempty"`
				Values []point           `json:"values,omitempty"`
			}
			var out []*result
			bySeries := map[string]*result{}
			for _, s := range ReferenceAnswer(t, reference, r.FormValue("query"), start, end, step) {
				p := point{float64(s.tMillis) / millisPerSecondF, strconv.FormatFloat(s.value*(1+drift), 'g', -1, 64)}
				key := labels.FromMap(s.labels).String()
				res, ok := bySeries[key]
				if !ok {
					res = &result{Metric: s.labels}
					bySeries[key] = res
					out = append(out, res)
				}
				if step == 0 {
					res.Value = &p
					continue
				}
				res.Values = append(res.Values, p)
			}
			resultType := "matrix"
			if step == 0 {
				resultType = "vector"
			}
			body := map[string]any{"status": "success", "data": map[string]any{"resultType": resultType, "result": out}}
			if err := json.NewEncoder(w).Encode(body); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
		}
		mux.HandleFunc("/api/v1/query", func(w http.ResponseWriter, r *http.Request) {
			at := wireTime(t, r.FormValue("time"))
			serve(w, r, at, at, 0)
		})
		mux.HandleFunc("/api/v1/query_range", func(w http.ResponseWriter, r *http.Request) {
			step, err := strconv.ParseFloat(r.FormValue("step"), 64)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			serve(w, r, wireTime(t, r.FormValue("start")), wireTime(t, r.FormValue("end")), time.Duration(step*float64(time.Second)))
		})
	})
}

// wireTime reads a request's float-seconds instant.
func wireTime(t *testing.T, raw string) time.Time {
	t.Helper()
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		t.Errorf("instant %q: %v", raw, err)
	}
	return time.UnixMilli(int64(math.Round(seconds * millisPerSecondF))).UTC()
}

// TestDriftAssertsAcceptADriftWithinTheBound asks the drift pins of a server
// whose every value drifts servedDrift from Prometheus's, and requires them
// to pass with the bound past it: the answer the real-ClickHouse lane's
// Welford deriv gives them.
func TestDriftAssertsAcceptADriftWithinTheBound(t *testing.T) {
	if mode := os.Getenv(driftAssertModeEnv); mode != "" {
		runDriftAssertChild(t, mode)
		return
	}
	t.Run("large-magnitude", func(t *testing.T) {
		server := driftingReference(t, LargeMagnitudeSeries, servedDrift)
		AssertLargeMagnitudeDrift(t, server, slices.Concat(LargeMagnitudeDeriv, LargeMagnitudePredictLinear), servedDriftBound)
	})
	t.Run("mixed-precision", func(t *testing.T) {
		AssertMixedPrecisionMatchesPrometheus(t, driftingReference(t, MixedPrecisionSeries, servedDrift), false, servedDriftBound)
	})
}

// runDriftAssertChild runs, in a child test binary, the drift pin mode names
// against a server it must reject.
func runDriftAssertChild(t *testing.T, mode string) {
	switch mode {
	case "past-bound":
		AssertLargeMagnitudeDrift(t, driftingReference(t, LargeMagnitudeSeries, servedDrift), LargeMagnitudeDeriv, servedDrift/2)
	case "large-magnitude-exact":
		AssertLargeMagnitudeDrift(t, driftingReference(t, LargeMagnitudeSeries, 0), LargeMagnitudeDeriv, servedDriftBound)
	case "mixed-precision-past-bound":
		AssertMixedPrecisionMatchesPrometheus(t, driftingReference(t, MixedPrecisionSeries, servedDrift), false, servedDrift/2)
	case "mixed-precision-exact":
		AssertMixedPrecisionMatchesPrometheus(t, driftingReference(t, MixedPrecisionSeries, 0), false, servedDriftBound)
	default:
		t.Fatalf("unknown %s %q", driftAssertModeEnv, mode)
	}
}

// TestDriftAssertsRejectAWrongDrift runs each drift pin, in a child test
// binary, against a server it must reject — a drift past the bound, and no
// drift at all — and requires the child to fail with that pin's message.
func TestDriftAssertsRejectAWrongDrift(t *testing.T) {
	for _, c := range []struct{ mode, want string }{
		{"past-bound", "past the measured drift"},
		{"large-magnitude-exact", "the drift this case pins is gone"},
		{"mixed-precision-past-bound", "past the measured drift"},
		{"mixed-precision-exact", "the drift this pin bounds is gone"},
	} {
		t.Run(c.mode, func(t *testing.T) {
			command := exec.Command(os.Args[0], "-test.run=^TestDriftAssertsAcceptADriftWithinTheBound$", "-test.v")
			command.Env = append(os.Environ(), driftAssertModeEnv+"="+c.mode)
			output, err := command.CombinedOutput()
			if err == nil {
				t.Fatalf("%s: the drift pin passed\n%s", c.mode, output)
			}
			if !strings.Contains(string(output), c.want) {
				t.Fatalf("%s: the drift pin failed without %q\n%s", c.mode, c.want, output)
			}
		})
	}
}
