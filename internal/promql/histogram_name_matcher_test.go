package promql

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chsql"
)

// TestHistogramNameAsMatcher_ReadsAsTheName pins that a histogram named by a
// `__name__` matcher answers with the statement of the same query over the bare name,
// under every shape a histogram function reads. The parser leaves the
// selector's own name empty for the matcher, so a lowering that reads that
// field routes the two apart.
func TestHistogramNameAsMatcher_ReadsAsTheName(t *testing.T) {
	t.Parallel()
	const step = 30 * time.Second
	end := time.Unix(1_700_000_000, 0).UTC()
	start := end.Add(-10 * time.Minute)
	functions := []string{
		`histogram_fraction(0, 3, %s)`, `histogram_quantile(0.9, %s)`, `histogram_quantile(scalar(vector(0.9)), %s)`,
		`histogram_count(%s)`, `histogram_sum(%s)`, `histogram_avg(%s)`, `histogram_stddev(%s)`, `histogram_stdvar(%s)`,
		`%s`, `count(%s)`, `last_over_time((%s)[2m:30s])`,
	}
	shapes := []string{
		`%s`, `(%s)`, `%s offset 1m`, `rate(%s[2m])`, `increase(%s[2m])`, `sum_over_time(%s[2m])`,
		`sum(%s)`, `sum by (job) (%s)`, `sum by (le) (%s)`, `avg(%s)`, `max(%s)`,
		`sum(rate(%s[2m]))`, `sum by (job) (rate(%s[2m]))`, `sum by (le) (rate(%s[2m]))`,
		`avg(rate(%s[2m]))`, `sum(increase(%s[2m]))`,
	}
	for _, name := range []string{"x_exp_hist", "x_bucket", "x"} {
		matcher := fmt.Sprintf(`{__name__=%q}`, name)
		for _, function := range functions {
			for _, shape := range shapes {
				query := func(selector string) string { return fmt.Sprintf(function, fmt.Sprintf(shape, selector)) }
				statement := func(q string) (string, []any) {
					sql, args, err := chsql.Emit(context.Background(), mustLowerRange(t, q, start, end, step))
					if err != nil {
						t.Fatalf("emit %q: %v", q, err)
					}
					return sql, args
				}
				gotSQL, gotArgs := statement(query(matcher))
				wantSQL, wantArgs := statement(query(name))
				if gotSQL != wantSQL || !reflect.DeepEqual(gotArgs, wantArgs) {
					t.Errorf("%s does not read as %s", query(matcher), query(name))
				}
			}
		}
	}
}
