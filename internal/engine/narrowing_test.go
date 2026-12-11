package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/optimizer"
)

// probeQuerier answers every statement with rows samples, or err, and
// counts the statements.
type probeQuerier struct {
	rows       int
	err        error
	statements int
}

func (q *probeQuerier) Query(context.Context, string, ...any) ([]chclient.Sample, error) {
	q.statements++
	return make([]chclient.Sample, q.rows), q.err
}

// narrowingScan is an emittable scan of table, standing in for a plan.
func narrowingScan(table string) chplan.Node {
	return &chplan.Scan{Table: table, Columns: []string{"MetricName", "Attributes", "TimeUnix", "Value"}, Roles: []chplan.Column{
		{Name: "MetricName", Role: chplan.RoleMetricName},
		{Name: "Attributes", Role: chplan.RoleAttributes},
		{Name: "TimeUnix", Role: chplan.RoleTimestamp},
		{Name: "Value", Role: chplan.RoleValue},
	}}
}

// TestNarrow_RunsTheNarrowingPlanOnlyWhenItsProbeReadsNoRow pins the
// engine's half of a [Narrowing]: the probe runs as a statement of its own,
// and the request keeps its main plan and guards when the probe reads a
// row, and runs the narrowing's plan and guards when it reads none. A probe
// that fails fails the request.
func TestNarrow_RunsTheNarrowingPlanOnlyWhenItsProbeReadsNoRow(t *testing.T) {
	t.Parallel()

	main, narrowed := narrowingScan("main_table"), narrowingScan("narrowed_table")
	mainGuards := []Guard{{Name: "main guard"}}
	narrowedGuards := []Guard{{Name: "narrowed guard"}}
	meta := func() Meta {
		return Meta{Guards: mainGuards, Narrowing: &Narrowing{
			Name: "test", Probe: narrowingScan("probe_table"), Plan: narrowed, Guards: narrowedGuards,
		}}
	}

	cases := []struct {
		name       string
		rows       int
		wantPlan   chplan.Node
		wantGuards []Guard
	}{
		{"the probe reads a row", 1, main, mainGuards},
		{"the probe reads no row", 0, narrowed, narrowedGuards},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := &probeQuerier{rows: c.rows}
			e := &Engine{Optimizer: optimizer.Default(), Client: q}
			plan, got, err := e.narrow(context.Background(), &tsGridStubLang{}, main, meta())
			if err != nil {
				t.Fatalf("narrow: %v", err)
			}
			if q.statements != 1 {
				t.Errorf("statements run = %d, want the probe alone", q.statements)
			}
			if plan != c.wantPlan {
				t.Errorf("plan = %v, want %v", plan, c.wantPlan)
			}
			if len(got.Guards) != 1 || got.Guards[0].Name != c.wantGuards[0].Name {
				t.Errorf("guards = %v, want %v", got.Guards, c.wantGuards)
			}
			if got.Narrowing != nil {
				t.Errorf("the narrowing is still on the meta the request runs with")
			}
		})
	}

	t.Run("the probe fails", func(t *testing.T) {
		probeErr := errors.New("probe refused")
		e := &Engine{Optimizer: optimizer.Default(), Client: &probeQuerier{err: probeErr}}
		if _, _, err := e.narrow(context.Background(), &tsGridStubLang{}, main, meta()); !errors.Is(err, probeErr) {
			t.Errorf("narrow = %v, want the probe's error", err)
		}
	})

	t.Run("no narrowing", func(t *testing.T) {
		q := &probeQuerier{}
		e := &Engine{Optimizer: optimizer.Default(), Client: q}
		plan, got, err := e.narrow(context.Background(), &tsGridStubLang{}, main, Meta{Guards: mainGuards})
		if err != nil || plan != main || q.statements != 0 || len(got.Guards) != 1 {
			t.Errorf("narrow = (%v, %v, %v) after %d statements, want the main plan and no statement", plan, got, err, q.statements)
		}
	})
}

// sqlRecordingQuerier answers the first statement with probeRows samples
// and every later one with none, recording each statement's SQL.
type sqlRecordingQuerier struct {
	probeRows int
	sql       []string
}

func (q *sqlRecordingQuerier) Query(_ context.Context, sql string, _ ...any) ([]chclient.Sample, error) {
	q.sql = append(q.sql, sql)
	if len(q.sql) == 1 {
		return make([]chclient.Sample, q.probeRows), nil
	}
	return nil, nil
}

// TestQueryPlan_RunsTheNarrowedPlanWhenItsProbeReadsNoRow pins that the
// eager query path narrows: it runs the probe first, then the narrowing's
// plan when the probe reads no row and the main plan when it reads one.
func TestQueryPlan_RunsTheNarrowedPlanWhenItsProbeReadsNoRow(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name      string
		probeRows int
		want      string
	}{
		{"the probe reads a row", 1, "main_table"},
		{"the probe reads no row", 0, "narrowed_table"},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := &sqlRecordingQuerier{probeRows: c.probeRows}
			e := &Engine{Optimizer: optimizer.Default(), Client: q}
			meta := Meta{Narrowing: &Narrowing{Name: "test", Probe: narrowingScan("probe_table"), Plan: narrowingScan("narrowed_table")}}
			if _, err := e.QueryPlan(context.Background(), &tsGridStubLang{}, narrowingScan("main_table"), meta); err != nil {
				t.Fatalf("QueryPlan: %v", err)
			}
			if len(q.sql) != 2 || !strings.Contains(q.sql[0], "probe_table") || !strings.Contains(q.sql[1], c.want) {
				t.Errorf("statements = %q, want the probe, then the statement reading %s", q.sql, c.want)
			}
		})
	}
}
