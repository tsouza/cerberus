package testsql

import (
	"slices"
	"strings"
	"testing"
)

func TestProjectionConjunctions(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		sql  string
		// want marks each reported AND with a `|` before its leading space.
		want string
	}{
		{
			name: "projection",
			sql:  "SELECT if(a = 1 AND b = 2, 1, 0) AS x FROM t",
			want: "SELECT if(a = 1| AND b = 2, 1, 0) AS x FROM t",
		},
		{
			name: "nested projection over a filtered subquery",
			sql:  "SELECT a AND b FROM (SELECT * FROM t WHERE c AND d) WHERE e AND f",
			want: "SELECT a| AND b FROM (SELECT * FROM t WHERE c AND d) WHERE e AND f",
		},
		{
			name: "filter clauses",
			sql:  "SELECT x FROM t PREWHERE a AND b WHERE c AND d GROUP BY x HAVING e AND f",
		},
		{
			name: "projection after a filter clause closes",
			sql:  "SELECT x FROM (SELECT y FROM t WHERE a AND b GROUP BY y) LIMIT 1",
		},
		{
			name: "lambda body",
			sql:  "SELECT arrayFilter(x -> x > 0 AND x < 9, arr) FROM t",
		},
		{
			name: "projection after a lambda argument",
			sql:  "SELECT arrayFilter(x -> x > 0 AND x < 9, arr) AND y FROM t",
			want: "SELECT arrayFilter(x -> x > 0 AND x < 9, arr)| AND y FROM t",
		},
		{
			name: "join condition",
			sql:  "SELECT * FROM a AS L INNER JOIN b AS R ON L.k = R.k AND L.s = R.s",
		},
		{
			name: "projection of the joined query after its condition",
			sql:  "SELECT * FROM (SELECT * FROM a AS L INNER JOIN b AS R ON L.k = R.k AND L.s = R.s) UNION ALL (SELECT p AND q FROM c)",
			want: "SELECT * FROM (SELECT * FROM a AS L INNER JOIN b AS R ON L.k = R.k AND L.s = R.s) UNION ALL (SELECT p| AND q FROM c)",
		},
		{
			name: "window frame",
			sql:  "SELECT sum(x) OVER (PARTITION BY k ORDER BY t ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM t",
		},
		{
			name: "quoted text",
			sql:  "SELECT concat('a AND b', x) FROM t",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var want []int
			if tc.want != "" {
				rest := tc.want
				for at := strings.IndexByte(rest, '|'); at >= 0; at = strings.IndexByte(rest, '|') {
					want = append(want, at)
					rest = rest[:at] + rest[at+1:]
				}
				if rest != tc.sql {
					t.Fatalf("want %q does not mark %q", tc.want, tc.sql)
				}
			}
			if got := ProjectionConjunctions(tc.sql); !slices.Equal(got, want) {
				t.Errorf("ProjectionConjunctions(%q) = %v, want %v", tc.sql, got, want)
			}
		})
	}
}
