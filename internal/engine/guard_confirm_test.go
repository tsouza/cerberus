package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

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
