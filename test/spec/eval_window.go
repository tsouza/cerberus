package spec

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// FixtureEvalInstant is the instant a fixture query without a window of its
// own is evaluated at: one second after the round-trip fixtures' seed
// timestamps (`toDateTime64('2026-01-01 00:00:00', 9)`), which keeps the
// seed inside the five-minute lookback an instant selector applies.
var FixtureEvalInstant = time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)

// PromQLRangeStart and PromQLRangeEnd are the window a PromQL fixture with a
// `range_step:` section is evaluated over.
var (
	PromQLRangeStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	PromQLRangeEnd   = PromQLRangeStart.Add(5 * time.Minute)
)

// PromQLAtStart and PromQLAtEnd are the start() and end() a PromQL fixture
// using `@ start()` or `@ end()` is evaluated with: small Unix-epoch values,
// so the SQL literals stay short.
var (
	PromQLAtStart = time.Unix(100, 0).UTC()
	PromQLAtEnd   = time.Unix(500, 0).UTC()
)

// FormatPromTime renders t as the Prometheus API's fractional Unix seconds,
// the form a `time`, `start` or `end` parameter takes.
func FormatPromTime(t time.Time) string {
	return strconv.FormatFloat(float64(t.UnixNano())/1e9, 'f', 3, 64)
}

// SectionRangeOneInstant names the PromQL fixture section (body ignored)
// that turns a `range_step:` window into the range of the one instant
// PromQLRangeEnd.
const SectionRangeOneInstant = "range_one_instant"

// PromQLRangeWindow is the [start, end] a PromQL fixture with a
// `range_step:` section is evaluated over.
func (c *Case) PromQLRangeWindow() (time.Time, time.Time) {
	if _, ok := c.Section(SectionRangeOneInstant); ok {
		return PromQLRangeEnd, PromQLRangeEnd
	}
	return PromQLRangeStart, PromQLRangeEnd
}

// WindowSections returns a LogQL fixture's optional `start:` / `end:`
// (RFC3339Nano) and `step:` (Go duration) sections. A missing or empty
// section is the zero value.
func (c *Case) WindowSections() (start, end time.Time, step time.Duration, err error) {
	if v, ok := c.Section("start"); ok && strings.TrimSpace(v) != "" {
		if start, err = time.Parse(time.RFC3339Nano, strings.TrimSpace(v)); err != nil {
			return time.Time{}, time.Time{}, 0, fmt.Errorf("start: %w", err)
		}
	}
	if v, ok := c.Section("end"); ok && strings.TrimSpace(v) != "" {
		if end, err = time.Parse(time.RFC3339Nano, strings.TrimSpace(v)); err != nil {
			return time.Time{}, time.Time{}, 0, fmt.Errorf("end: %w", err)
		}
	}
	if v, ok := c.Section("step"); ok && strings.TrimSpace(v) != "" {
		if step, err = time.ParseDuration(strings.TrimSpace(v)); err != nil {
			return time.Time{}, time.Time{}, 0, fmt.Errorf("step: %w", err)
		}
	}
	return start, end, step, nil
}

// SectionMetricsWindow names the TraceQL fixture section that wraps a
// metrics pipeline in the /api/metrics/query_range request window.
const SectionMetricsWindow = "metrics_window"

// metricsWindowFieldCount is the number of whitespace-separated fields a
// `metrics_window:` section carries: start, end (Unix seconds) and step
// (seconds).
const metricsWindowFieldCount = 3

// MetricsWindow returns the request window and step a TraceQL fixture's
// `metrics_window:` section declares, and whether it declares one.
func (c *Case) MetricsWindow() (start, end time.Time, step time.Duration, ok bool, err error) {
	v, ok := c.Section(SectionMetricsWindow)
	if !ok {
		return time.Time{}, time.Time{}, 0, false, nil
	}
	fields := strings.Fields(v)
	if len(fields) != metricsWindowFieldCount {
		return time.Time{}, time.Time{}, 0, true, fmt.Errorf("fixture %s: %s wants start, end (Unix seconds) and step (seconds), got %q", c.Name, SectionMetricsWindow, v)
	}
	var secs [metricsWindowFieldCount]int64
	for i, f := range fields {
		if secs[i], err = strconv.ParseInt(f, 10, 64); err != nil {
			return time.Time{}, time.Time{}, 0, true, fmt.Errorf("fixture %s: bad %s field %q: %w", c.Name, SectionMetricsWindow, f, err)
		}
	}
	if secs[2] <= 0 {
		return time.Time{}, time.Time{}, 0, true, fmt.Errorf("fixture %s: %s step must be positive, got %d", c.Name, SectionMetricsWindow, secs[2])
	}
	return time.Unix(secs[0], 0).UTC(), time.Unix(secs[1], 0).UTC(), time.Duration(secs[2]) * time.Second, true, nil
}
