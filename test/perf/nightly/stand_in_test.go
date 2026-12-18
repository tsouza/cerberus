package nightly

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

func TestStandInStatements_WriteEveryMetricTheSentinelsSelect(t *testing.T) {
	const series = 37
	stmts := standInStatements(series)
	joined := strings.Join(stmts, "\n")
	for _, want := range []string{
		histogramMetric, sumMetric, gaugeMetric, scrubbedHistogramRoute, scrubbedMethod, scrubbedRareStatusClass,
		"numbers(" + strconv.Itoa(series) + ")", "range(" + strconv.Itoa(len(standInBounds)+1) + ")",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("the stand-in statements never mention %q", want)
		}
	}
	samples := int(standInCaptureEnd.Sub(standInCaptureStart)/standInSampleStep) + 1
	if !strings.Contains(joined, "numbers("+strconv.Itoa(samples)+")") {
		t.Errorf("the stand-in does not write one sample every %v over the capture (%d samples)", standInSampleStep, samples)
	}
	for _, s := range Sentinels {
		if s.WindowStart.IsZero() {
			continue
		}
		if s.WindowStart.Before(standInCaptureStart) || s.WindowEnd.After(standInCaptureEnd) {
			t.Errorf("sentinel %s's window [%v, %v] leaves the stand-in's capture", s.Name, s.WindowStart, s.WindowEnd)
		}
	}
}

// fakeConn is the part of a ClickHouse connection SeedStandIn uses.
type fakeConn struct {
	driver.Conn
	execs   []string
	failOn  int
	counted uint64
}

func (c *fakeConn) Exec(_ context.Context, query string, _ ...any) error {
	c.execs = append(c.execs, query)
	if len(c.execs) == c.failOn {
		return errors.New("refused")
	}
	return nil
}

func (c *fakeConn) QueryRow(context.Context, string, ...any) driver.Row { return fakeRow{c.counted} }

type fakeRow struct{ n uint64 }

func (r fakeRow) Scan(dest ...any) error {
	*dest[0].(*uint64) = r.n
	return nil
}
func (fakeRow) ScanStruct(any) error { return nil }
func (fakeRow) Err() error           { return nil }

func TestSeedStandIn_RunsEveryStatementAndCounts(t *testing.T) {
	conn := &fakeConn{counted: 42}
	rows, err := SeedStandIn(context.Background(), conn, 3)
	if err != nil || rows != 42 || len(conn.execs) != len(standInStatements(3)) {
		t.Fatalf("rows %d, err %v, %d statements run; want 42, nil, %d", rows, err, len(conn.execs), len(standInStatements(3)))
	}
	if _, err := SeedStandIn(context.Background(), &fakeConn{failOn: 2}, 3); err == nil {
		t.Fatal("a refused statement did not fail the seed")
	}
}

func TestSentinelRequest(t *testing.T) {
	params := func(time.Time, time.Time) url.Values { return url.Values{"query": {"up"}} }
	window := Sentinel{Path: queryRangePath, Params: params, WindowStart: time.Unix(100, 0), WindowEnd: time.Unix(200, 0), Step: time.Minute}
	if path, p := window.Request(); path != queryRangePath || p.Get("start") != "100.000" || p.Get("end") != "200.000" || p.Get("step") != "1m0s" {
		t.Errorf("a windowed sentinel requests %s %v", path, p)
	}
	instant := Sentinel{Path: "/api/v1/query", Params: params, WindowStart: time.Unix(300, 0), WindowEnd: time.Unix(300, 0)}
	if _, p := instant.Request(); p.Get("time") != "300.000" || p.Has("start") {
		t.Errorf("a one-instant sentinel requests %v", p)
	}
	shared := Sentinel{Path: queryRangePath, Params: params}
	if _, p := shared.Request(); p.Get("step") != sentinelStep.String() || p.Get("start") == "" {
		t.Errorf("a sentinel on the sample's window requests %v", p)
	}
}
