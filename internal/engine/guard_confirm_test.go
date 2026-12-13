package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/optimizer"
)

// tableValueQuerier answers a statement reading a table named in values
// with one sample per value, and records each statement's SQL.
type tableValueQuerier struct {
	values map[string][]float64
	sql    []string
}

func (q *tableValueQuerier) Query(_ context.Context, sql string, _ ...any) ([]chclient.Sample, error) {
	q.sql = append(q.sql, sql)
	for table, vs := range q.values {
		if strings.Contains(sql, table) {
			out := make([]chclient.Sample, len(vs))
			for i, v := range vs {
				out[i].Value = v
			}
			return out, nil
		}
	}
	return nil, nil
}

// TestRunGuards_Confirm pins [Guard.Confirm]: Check is applied to Plan's
// values first; only a rejection runs Confirm, and the request fails only
// when Check rejects Confirm's values too.
func TestRunGuards_Confirm(t *testing.T) {
	t.Parallel()

	errOutOfDomain := errors.New("out of domain")
	check := func(values []float64) error {
		for _, v := range values {
			if v > 1 {
				return errOutOfDomain
			}
		}
		return nil
	}
	for _, c := range []struct {
		name       string
		plan       []float64
		confirm    []float64
		wantErr    bool
		statements int
	}{
		{"plan in domain: confirm never runs", []float64{0.5}, []float64{2}, false, 1},
		{"plan rejected, confirm in domain: the request proceeds", []float64{2}, nil, false, 2},
		{"plan and confirm rejected: the request fails", []float64{2}, []float64{2}, true, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			q := &tableValueQuerier{values: map[string][]float64{"plan_table": c.plan, "confirm_table": c.confirm}}
			e := &Engine{Optimizer: optimizer.Default(), Client: q}
			meta := Meta{Guards: []Guard{{
				Name: "factor", Plan: narrowingScan("plan_table"), Check: check, Confirm: narrowingScan("confirm_table"),
			}}}
			err := e.runGuards(context.Background(), &tsGridStubLang{}, meta)
			var ge *GuardError
			if c.wantErr != errors.As(err, &ge) || (c.wantErr && !errors.Is(err, errOutOfDomain)) {
				t.Fatalf("runGuards = %v; want a GuardError: %v", err, c.wantErr)
			}
			if len(q.sql) != c.statements {
				t.Fatalf("statements run = %d; want %d", len(q.sql), c.statements)
			}
		})
	}
}

// sampleQuerier answers every statement with samples.
type sampleQuerier struct{ samples []chclient.Sample }

func (q sampleQuerier) Query(context.Context, string, ...any) ([]chclient.Sample, error) {
	return append([]chclient.Sample(nil), q.samples...), nil
}

// TestRunGuards_ValuesInTimestampThenNameOrder pins the order a guard's
// Check reads its values in: by timestamp, and within one timestamp by
// metric name, whatever order the statement returned its rows in. A guard
// that projects several quantities per step relies on the second key.
func TestRunGuards_ValuesInTimestampThenNameOrder(t *testing.T) {
	t.Parallel()

	at := func(sec int64) time.Time { return time.Unix(sec, 0).UTC() }
	q := sampleQuerier{samples: []chclient.Sample{
		{MetricName: "tf", Timestamp: at(2), Value: 4},
		{MetricName: "sf", Timestamp: at(2), Value: 3},
		{MetricName: "tf", Timestamp: at(1), Value: 2},
		{MetricName: "sf", Timestamp: at(1), Value: 1},
	}}
	var got []float64
	e := &Engine{Optimizer: optimizer.Default(), Client: q}
	meta := Meta{Guards: []Guard{{
		Name: "pair", Plan: narrowingScan("plan_table"),
		Check: func(values []float64) error { got = values; return nil },
	}}}
	if err := e.runGuards(context.Background(), &tsGridStubLang{}, meta); err != nil {
		t.Fatal(err)
	}
	if want := []float64{1, 2, 3, 4}; !slices.Equal(got, want) {
		t.Fatalf("Check read %v; want %v", got, want)
	}
}
