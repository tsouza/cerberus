package latencygate

import (
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tsouza/cerberus/internal/logql/lsyntax"
	traceqlast "github.com/tsouza/cerberus/internal/traceql/ast"
	"github.com/tsouza/cerberus/test/perf/nightly"
	"github.com/tsouza/cerberus/test/perf/smoke"
	"github.com/tsouza/cerberus/test/spec"
)

// Where a shape comes from.
const (
	SourceFixture = "fixture"
	SourceNightly = "nightly"
	SourceSmoke   = "smoke"
)

// Shape is one request of the corpus: what both builds are asked, and, for
// a fixture, the seed it reads.
type Shape struct {
	// ID names the shape in the report: `<head>/<fixture>` for a fixture,
	// `<source>/<sentinel>` for a sentinel.
	ID     string
	Source string
	Path   string
	Params url.Values
	// Seed is a fixture's seed script, written into the gate dataset under
	// FixtureLabel=Label, the label its request's selectors match. A
	// sentinel's data is its source's stand-in.
	Seed  string
	Label string
}

// fixtureLabelPrefix starts every fixture's FixtureLabel value, which is the
// prefix and the fixture's position in the corpus: a short value keeps the
// isolated query close to the fixture's own length.
const fixtureLabelPrefix = "f"

// fixtureHeads are the test/spec directories whose executable fixtures the
// corpus takes, each with the request its fixtures map to.
var fixtureHeads = []struct {
	dir     string
	request func(c *spec.Case, label string) (path string, params url.Values, err error)
}{
	{"promql", promqlRequest},
	{"logql", logqlRequest},
	{"traceql", traceqlRequest},
}

// Unmeasurable is a fixture the gate cannot turn into a request, or
// whose seed it cannot load, and why: the report names it, and the rest of
// the corpus is measured without it.
type Unmeasurable struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// Corpus is every shape the gate measures: each executable fixture under
// repoRoot's test/spec (one with a seed, expected rows and SQL, the
// round-trip set), then the perf-nightly and perf-smoke sentinels. A
// fixture that does not load, or whose request cannot be built, is
// returned among the unmeasurable instead; err is for a tree the corpus
// cannot be read from at all.
func Corpus(repoRoot string) ([]Shape, []Unmeasurable, error) {
	var (
		shapes       []Shape
		unmeasurable []Unmeasurable
	)
	for _, head := range fixtureHeads {
		paths, err := filepath.Glob(filepath.Join(repoRoot, "test", "spec", head.dir, "*.txtar"))
		if err != nil {
			return nil, nil, err
		}
		slices.Sort(paths)
		for _, path := range paths {
			id := head.dir + "/" + strings.TrimSuffix(filepath.Base(path), ".txtar")
			shape, ok, err := fixtureShape(head.request, head.dir, path, fixtureLabelPrefix+strconv.Itoa(len(shapes)))
			if err != nil {
				unmeasurable = append(unmeasurable, Unmeasurable{ID: id, Reason: err.Error()})
				continue
			}
			if ok {
				shapes = append(shapes, shape)
			}
		}
	}
	for _, s := range nightly.Sentinels {
		path, params := s.Request()
		shapes = append(shapes, Shape{ID: SourceNightly + "/" + s.Name, Source: SourceNightly, Path: path, Params: params})
	}
	for _, s := range smoke.Sentinels {
		path, params := s.Request(smoke.SentinelWindowEnd.Add(-s.Window), smoke.SentinelWindowEnd)
		shapes = append(shapes, Shape{ID: SourceSmoke + "/" + s.Name, Source: SourceSmoke, Path: path, Params: params})
	}
	return shapes, unmeasurable, nil
}

// fixtureShape is the shape of the fixture at path, labelled label. ok is
// false for a fixture outside the round-trip set, which the gate does not
// measure.
func fixtureShape(request func(*spec.Case, string) (string, url.Values, error), dir, path, label string) (shape Shape, ok bool, err error) {
	c, err := spec.Load(path)
	if err != nil {
		return Shape{}, false, err
	}
	rt, err := spec.LoadRoundTrip(c)
	if err != nil {
		return Shape{}, false, err
	}
	if !rt.IsRoundTrip() || strings.TrimSpace(rt.SQL) == "" {
		return Shape{}, false, nil
	}
	reqPath, params, err := request(c, label)
	if err != nil {
		return Shape{}, false, err
	}
	return Shape{
		ID: dir + "/" + c.Name, Source: SourceFixture, Path: reqPath, Params: params,
		Seed: rt.Seed, Label: label,
	}, true, nil
}

// promqlRequest is the Prometheus API request a PromQL fixture's lowering
// corresponds to (internal/promql/lower_test.go): a metadata endpoint over
// [PromQLAtStart, PromQLAtEnd] for a metadata fixture, a range over that
// window for one using `@ start()` / `@ end()`, a range over
// PromQLRangeWindow at the fixture's step for one with `range_step:`, and an
// instant query at FixtureEvalInstant for every other one.
func promqlRequest(c *spec.Case, label string) (string, url.Values, error) {
	query, ok := c.Section("query.promql")
	if !ok {
		return "", nil, fmt.Errorf("no query.promql section")
	}
	isolated, err := isolatePromQL(strings.TrimSpace(query), label)
	if err != nil {
		return "", nil, err
	}
	window := url.Values{"start": {spec.FormatPromTime(spec.PromQLAtStart)}, "end": {spec.FormatPromTime(spec.PromQLAtEnd)}}
	if label, ok := c.Section("metadata_label_values"); ok {
		window.Set("match[]", isolated)
		return "/api/v1/label/" + url.PathEscape(strings.TrimSpace(label)) + "/values", window, nil
	}
	if _, ok := c.Section("metadata_label_names"); ok {
		window.Set("match[]", isolated)
		return "/api/v1/labels", window, nil
	}
	if strings.Contains(query, "@ start()") || strings.Contains(query, "@ end()") {
		window.Set("query", isolated)
		window.Set("step", strconv.FormatFloat(spec.PromQLAtEnd.Sub(spec.PromQLAtStart).Seconds(), 'f', -1, 64))
		return "/api/v1/query_range", window, nil
	}
	if rs, ok := c.Section("range_step"); ok {
		step, err := time.ParseDuration(strings.TrimSpace(rs))
		if err != nil {
			return "", nil, fmt.Errorf("range_step: %w", err)
		}
		start, end := c.PromQLRangeWindow()
		return "/api/v1/query_range", url.Values{
			"query": {isolated}, "start": {spec.FormatPromTime(start)}, "end": {spec.FormatPromTime(end)},
			"step": {strconv.FormatFloat(step.Seconds(), 'f', -1, 64)},
		}, nil
	}
	return "/api/v1/query", url.Values{"query": {isolated}, "time": {spec.FormatPromTime(spec.FixtureEvalInstant)}}, nil
}

// logqlLookback is how far before its end a LogQL fixture's log query (one
// that selects lines rather than computing a sample) reads, when the fixture
// names no window: the instant lookback a log fixture's seed sits inside.
const logqlLookback = time.Hour

// logqlRequest is the Loki API request a LogQL fixture's lowering
// corresponds to (internal/logql/lower_test.go): a range query over the
// fixture's start, end and step sections, an instant query at the window's
// end when it has no step, and at FixtureEvalInstant when it has no window.
// A log query reads lines over the window, or the logqlLookback before the
// instant.
func logqlRequest(c *spec.Case, label string) (string, url.Values, error) {
	query, ok := c.Section("query.logql")
	if !ok {
		return "", nil, fmt.Errorf("no query.logql section")
	}
	isolated, err := isolateLogQL(strings.TrimSpace(query), label)
	if err != nil {
		return "", nil, err
	}
	expr, err := lsyntax.ParseExprWithoutValidation(isolated)
	if err != nil {
		return "", nil, err
	}
	start, end, step, err := c.WindowSections()
	if err != nil {
		return "", nil, err
	}
	instant := spec.FixtureEvalInstant
	if !end.IsZero() {
		instant = end
	}
	nanos := func(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }
	if _, sample := expr.(lsyntax.SampleExpr); !sample {
		if start.IsZero() {
			start = instant.Add(-logqlLookback)
		}
		return "/loki/api/v1/query_range", url.Values{"query": {isolated}, "start": {nanos(start)}, "end": {nanos(instant)}}, nil
	}
	if step > 0 {
		return "/loki/api/v1/query_range", url.Values{
			"query": {isolated}, "start": {nanos(start)}, "end": {nanos(end)},
			"step": {strconv.FormatFloat(step.Seconds(), 'f', -1, 64)},
		}, nil
	}
	return "/loki/api/v1/query", url.Values{"query": {isolated}, "time": {nanos(instant)}}, nil
}

// seedSpanStep is the step a TraceQL metrics fixture with no metrics window
// is requested at, over the span its seed's timestamps cover, and the
// granularity of that span.
const seedSpanStep = time.Minute

// seedTimestamp matches a timestamp literal in a seed script.
var seedTimestamp = regexp.MustCompile(`toDateTime64\('([0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2})`)

// seedSpan is the window a TraceQL fixture naming no window of its own is
// requested over: from the minute of its seed's earliest
// timestamp literal to one seedSpanStep past the minute of its latest, or
// the first seedSpanStep of the Unix epoch, the timestamp a seed row without
// one is backfilled with (internal/testsql), when the seed writes none.
func seedSpan(c *spec.Case) (time.Time, time.Time, error) {
	seed, _ := c.Section("seed")
	var first, last time.Time
	for _, m := range seedTimestamp.FindAllStringSubmatch(seed, -1) {
		ts, err := time.Parse(time.DateTime, m[1])
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("seed timestamp %q: %w", m[1], err)
		}
		if first.IsZero() || ts.Before(first) {
			first = ts
		}
		if ts.After(last) {
			last = ts
		}
	}
	if first.IsZero() {
		first, last = time.Unix(0, 0).UTC(), time.Unix(0, 0).UTC()
	}
	return first.Truncate(seedSpanStep), last.Truncate(seedSpanStep).Add(seedSpanStep), nil
}

// traceqlRequest is the Tempo API request a TraceQL fixture's lowering
// corresponds to (internal/traceql/lower_test.go): a metrics query over the
// fixture's metrics window, and a search over its search window with its
// trace limit when it names one; a fixture naming no window is requested
// over its seed's span.
func traceqlRequest(c *spec.Case, label string) (string, url.Values, error) {
	query, ok := c.Section("query.traceql")
	if !ok {
		return "", nil, fmt.Errorf("no query.traceql section")
	}
	query = strings.TrimSpace(query)
	root, err := traceqlast.Parse(query)
	if err != nil {
		return "", nil, err
	}
	isolated, err := isolateTraceQL(query, label)
	if err != nil {
		return "", nil, err
	}
	seconds := func(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }
	if root.MetricsPipeline != nil || root.MetricsSecondStage != nil {
		start, end, step, ok, err := c.MetricsWindow()
		if err != nil {
			return "", nil, err
		}
		if !ok {
			if start, end, err = seedSpan(c); err != nil {
				return "", nil, err
			}
			step = seedSpanStep
		}
		return "/api/metrics/query_range", url.Values{
			"q": {isolated}, "start": {seconds(start)}, "end": {seconds(end)},
			"step": {strconv.FormatFloat(step.Seconds(), 'f', -1, 64) + "s"},
		}, nil
	}
	params := url.Values{"q": {isolated}}
	start, end, ok, err := c.SearchWindow()
	if err != nil {
		return "", nil, err
	}
	if !ok {
		// A windowless search reads only the most recent hour, which no
		// seed is in: the search covers the seed's span instead.
		if start, end, err = seedSpan(c); err != nil {
			return "", nil, err
		}
	}
	params.Set("start", seconds(start))
	params.Set("end", seconds(end))
	if n, ok, err := c.SearchLimit(); err != nil {
		return "", nil, err
	} else if ok {
		params.Set("limit", strconv.Itoa(n))
	}
	return "/api/search", params, nil
}
