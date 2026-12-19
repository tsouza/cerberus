//go:build chdb

package profile

import (
	"reflect"
	"testing"
)

func TestPlanOperatorDetection(t *testing.T) {
	tests := []struct {
		name  string
		plan  string
		cross bool
		array bool
		rcte  bool
	}{
		{
			name:  "cross join",
			plan:  "  Join (JOIN FillRightFirst)\n  Type: CROSS\n  Strictness: UNSPECIFIED",
			cross: true,
		},
		{
			name: "inner join is not cross",
			plan: "  Join (JOIN FillRightFirst)\n  Type: INNER\n",
		},
		{
			name:  "array join",
			plan:  "  ArrayJoin (ARRAY JOIN)\n  ARRAY JOIN __array_join_exp_1\n",
			array: true,
		},
		{
			name: "recursive cte",
			plan: `  ReadFromRecursiveCTEStep ((WITH RECURSIVE cte AS (...)) AS __table1)`,
			rcte: true,
		},
		{
			name: "plain scan, no fan-out operators",
			plan: "Expression\n  ReadFromMergeTree (default.t)\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := planHasCrossJoin(tc.plan); got != tc.cross {
				t.Errorf("planHasCrossJoin = %v, want %v", got, tc.cross)
			}
			if got := planHasArrayJoin(tc.plan); got != tc.array {
				t.Errorf("planHasArrayJoin = %v, want %v", got, tc.array)
			}
			if got := planHasRecursiveCTE(tc.plan); got != tc.rcte {
				t.Errorf("planHasRecursiveCTE = %v, want %v", got, tc.rcte)
			}
		})
	}
}

func TestFromSourceLevels(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{
			name:  "bare scan, no nesting",
			query: "SELECT a FROM t WHERE a > 1",
			want:  []string{"SELECT a FROM t WHERE a > 1"},
		},
		{
			name:  "one nested level",
			query: "SELECT x FROM (SELECT a AS x FROM t) WHERE x > 1",
			want: []string{
				"SELECT x FROM (SELECT a AS x FROM t) WHERE x > 1",
				"SELECT a AS x FROM t",
			},
		},
		{
			name:  "two nested levels descend leftmost",
			query: "SELECT z FROM (SELECT y AS z FROM (SELECT a AS y FROM t))",
			want: []string{
				"SELECT z FROM (SELECT y AS z FROM (SELECT a AS y FROM t))",
				"SELECT y AS z FROM (SELECT a AS y FROM t)",
				"SELECT a AS y FROM t",
			},
		},
		{
			name:  "relational WITH at depth 0 is inlined and descended",
			query: "WITH c AS (SELECT 1) SELECT * FROM c",
			want:  []string{"SELECT * FROM (SELECT 1)", "SELECT 1"},
		},
		{
			name:  "scalar WITH binding at depth 0 is inlined and descended",
			query: "WITH (SELECT 1) AS m SELECT * FROM (SELECT m)",
			want:  []string{"SELECT * FROM (SELECT (SELECT 1))", "SELECT (SELECT 1)"},
		},
		{
			name:  "FROM source is a table function, not a subquery",
			query: "SELECT a FROM merge(currentDatabase(), '^t$') WHERE a > 1",
			want:  []string{"SELECT a FROM merge(currentDatabase(), '^t$') WHERE a > 1"},
		},
		{
			name:  "inlines a relational CTE at an inner level and keeps descending",
			query: "SELECT x FROM (WITH c AS (SELECT 1) SELECT n AS x FROM c)",
			want: []string{
				"SELECT x FROM (WITH c AS (SELECT 1) SELECT n AS x FROM c)",
				"SELECT n AS x FROM (SELECT 1)",
				"SELECT 1",
			},
		},
		{
			name:  "descends every UNION ALL arm",
			query: "SELECT x FROM (SELECT a AS x FROM (SELECT a FROM left_t) UNION ALL SELECT b AS x FROM right_t)",
			want: []string{
				"SELECT x FROM (SELECT a AS x FROM (SELECT a FROM left_t) UNION ALL SELECT b AS x FROM right_t)",
				"SELECT a AS x FROM (SELECT a FROM left_t) UNION ALL SELECT b AS x FROM right_t",
				"SELECT a AS x FROM (SELECT a FROM left_t)",
				"SELECT a FROM left_t",
				"SELECT b AS x FROM right_t",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := fromSourceLevels(tc.query)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("fromSourceLevels mismatch\n got = %#v\nwant = %#v", got, tc.want)
			}
		})
	}
}

func TestDecomposeQueryMarksEveryUnionLeafAsScanSource(t *testing.T) {
	query := "SELECT x FROM (SELECT a AS x FROM (SELECT a FROM left_t) UNION ALL SELECT b AS x FROM right_t)"
	got := decomposeQuery(query, 0)
	var scanSources []string
	for _, level := range got.levels {
		if level.scanSource {
			scanSources = append(scanSources, level.query)
		}
	}
	want := []string{"SELECT a FROM left_t", "SELECT b AS x FROM right_t"}
	if !reflect.DeepEqual(scanSources, want) {
		t.Errorf("scan sources mismatch\n got = %#v\nwant = %#v", scanSources, want)
	}
}

func TestSplitTopLevelUnionAllShieldsNestedAndQuotedTokens(t *testing.T) {
	query := "SELECT 'UNION ALL' AS s FROM (SELECT 1 UNION ALL SELECT 2) UNION ALL SELECT 3"
	want := []string{"SELECT 'UNION ALL' AS s FROM (SELECT 1 UNION ALL SELECT 2)", "SELECT 3"}
	if got := splitTopLevelUnionAll(query); !reflect.DeepEqual(got, want) {
		t.Errorf("splitTopLevelUnionAll mismatch\n got = %#v\nwant = %#v", got, want)
	}
}

// TestLevelsWithReasons pins the honesty-relevant half of the descent:
// a non-recursive WITH-prefixed level (CTE reference / pre-rendered
// subquery splice) must produce an uncountable reason naming its depth,
// while a RECURSIVE CTE — deliberately handled elsewhere via the
// EXPLAIN-derived Record.HasRecursiveCTE flag, to avoid double-counting
// a leftmost-chain recursive step and missing a JOIN-branch one — must
// produce no reason from this function at all. See issue #1519 part 2.
func TestLevelsWithReasons(t *testing.T) {
	tests := []struct {
		name        string
		query       string
		wantLevels  []string
		wantReasons []string
	}{
		{
			name:        "no WITH at all — nothing uncountable",
			query:       "SELECT a FROM (SELECT b AS a FROM t)",
			wantLevels:  []string{"SELECT a FROM (SELECT b AS a FROM t)", "SELECT b AS a FROM t"},
			wantReasons: nil,
		},
		{
			name:        "non-recursive relational WITH at depth 0 — inlined and descended",
			query:       "WITH c AS (SELECT 1) SELECT * FROM c",
			wantLevels:  []string{"SELECT * FROM (SELECT 1)", "SELECT 1"},
			wantReasons: nil,
		},
		{
			name:        "non-recursive relational WITH nested at depth 1 — inlined and descended",
			query:       "SELECT x FROM (WITH c AS (SELECT 1) SELECT n AS x FROM c)",
			wantLevels:  []string{"SELECT x FROM (WITH c AS (SELECT 1) SELECT n AS x FROM c)", "SELECT n AS x FROM (SELECT 1)", "SELECT 1"},
			wantReasons: nil,
		},
		{
			// RangeBucketFanout's fold-cost guard: the collapse is named
			// once and referenced from the guarded read AND from the probe's
			// scalar subquery. The leftmost descent must reach the collapse
			// body through the name.
			name: "fold-cost guard shape — the CTE body reached through its reference",
			query: "WITH _rbf_group_1 AS (SELECT k, groupArray(v) AS vs FROM (SELECT k, v FROM t) GROUP BY k) " +
				"SELECT * FROM _rbf_group_1 WHERE throwIf((SELECT sum(length(vs)) FROM _rbf_group_1) > 5, 'x') = 0",
			wantLevels: []string{
				"SELECT * FROM (SELECT k, groupArray(v) AS vs FROM (SELECT k, v FROM t) GROUP BY k) WHERE throwIf((SELECT sum(length(vs)) FROM (SELECT k, groupArray(v) AS vs FROM (SELECT k, v FROM t) GROUP BY k)) > 5, 'x') = 0",
				"SELECT k, groupArray(v) AS vs FROM (SELECT k, v FROM t) GROUP BY k",
				"SELECT k, v FROM t",
			},
			wantReasons: nil,
		},
		{
			name:        "scalar WITH binding at depth 0 — inlined, every level countable",
			query:       "WITH (SELECT max(a) FROM t) AS m SELECT * FROM (SELECT a FROM t WHERE a < m)",
			wantLevels:  []string{"SELECT * FROM (SELECT a FROM t WHERE a < (SELECT max(a) FROM t))", "SELECT a FROM t WHERE a < (SELECT max(a) FROM t)"},
			wantReasons: nil,
		},
		{
			name:        "literal-array WITH binding at depth 0 — uncountable",
			query:       "WITH [1, 2] AS m SELECT * FROM (SELECT a FROM t WHERE has(m, a))",
			wantLevels:  []string{"WITH [1, 2] AS m SELECT * FROM (SELECT a FROM t WHERE has(m, a))"},
			wantReasons: []string{uncountableCTEReason(0)},
		},
		{
			name:        "recursive WITH at depth 0 — no reason from this function",
			query:       "WITH RECURSIVE c AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM c WHERE n<5) SELECT * FROM c",
			wantLevels:  []string{"WITH RECURSIVE c AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM c WHERE n<5) SELECT * FROM c"},
			wantReasons: nil,
		},
		{
			name:        "recursive WITH nested at depth 1 — no reason from this function",
			query:       "SELECT x FROM (WITH RECURSIVE c AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM c WHERE n<5) SELECT n AS x FROM c)",
			wantLevels:  []string{"SELECT x FROM (WITH RECURSIVE c AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM c WHERE n<5) SELECT n AS x FROM c)"},
			wantReasons: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotLevels, gotReasons := levelsWithReasons(tc.query)
			if !reflect.DeepEqual(gotLevels, tc.wantLevels) {
				t.Errorf("levels mismatch\n got = %#v\nwant = %#v", gotLevels, tc.wantLevels)
			}
			if !reflect.DeepEqual(gotReasons, tc.wantReasons) {
				t.Errorf("reasons mismatch\n got = %#v\nwant = %#v", gotReasons, tc.wantReasons)
			}
		})
	}
}

// TestInlineRelationalCTEs pins the substitution [decomposeQuery] relies
// on: every whole-word reference (outside string literals, in later bodies
// and in the tail) is replaced by the parenthesised body, in declaration
// order, and the shapes the inliner cannot rewrite faithfully are refused
// untouched.
func TestInlineCTEs(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  string
		ok    bool
	}{
		{
			name:  "single CTE, two references",
			query: "WITH c AS (SELECT 1 AS n) SELECT * FROM c WHERE (SELECT count() FROM c) > 0",
			want:  "SELECT * FROM (SELECT 1 AS n) WHERE (SELECT count() FROM (SELECT 1 AS n)) > 0",
			ok:    true,
		},
		{
			name:  "chained CTEs — the later body references the earlier name",
			query: "WITH a AS (SELECT 1 AS n), b AS (SELECT n FROM a) SELECT * FROM b",
			want:  "SELECT * FROM (SELECT n FROM (SELECT 1 AS n))",
			ok:    true,
		},
		{
			name:  "a string literal spelling the name is not a reference",
			query: "WITH c AS (SELECT 1) SELECT 'c' FROM c",
			want:  "SELECT 'c' FROM (SELECT 1)",
			ok:    true,
		},
		{
			name:  "a longer identifier containing the name is not a reference",
			query: "WITH c AS (SELECT 1) SELECT cc FROM c",
			want:  "SELECT cc FROM (SELECT 1)",
			ok:    true,
		},
		{
			name:  "recursive head refused",
			query: "WITH RECURSIVE c AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM c WHERE n<5) SELECT * FROM c",
			want:  "WITH RECURSIVE c AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM c WHERE n<5) SELECT * FROM c",
			ok:    false,
		},
		{
			name:  "scalar binding read twice",
			query: "WITH (SELECT 1) AS m SELECT m + m",
			want:  "SELECT (SELECT 1) + (SELECT 1)",
			ok:    true,
		},
		{
			name:  "relational and scalar entries — the scalar reads the relation",
			query: "WITH c AS (SELECT 1 AS n), (SELECT max(n) FROM c) AS m SELECT * FROM c WHERE n = m",
			want:  "SELECT * FROM (SELECT 1 AS n) WHERE n = (SELECT max(n) FROM (SELECT 1 AS n))",
			ok:    true,
		},
		{
			name:  "unbalanced scalar entry refused",
			query: "WITH (SELECT 1 AS m SELECT m",
			want:  "WITH (SELECT 1 AS m SELECT m",
			ok:    false,
		},
		{
			name:  "literal-array binding refused",
			query: "WITH [1, 2] AS m SELECT m",
			want:  "WITH [1, 2] AS m SELECT m",
			ok:    false,
		},
		{
			name:  "no WITH head refused",
			query: "SELECT 1",
			want:  "SELECT 1",
			ok:    false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := inlineCTEs(tc.query)
			if ok != tc.ok || got != tc.want {
				t.Errorf("inlineCTEs(%q)\n got = %q, %v\nwant = %q, %v", tc.query, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestLeftmostFromSubquery(t *testing.T) {
	tests := []struct {
		query  string
		want   string
		wantOK bool
	}{
		{"SELECT a FROM (SELECT b FROM t)", "SELECT b FROM t", true},
		{"SELECT a FROM t", "", false},
		{"SELECT a FROM merge(db, 'x')", "", false},
		// IN-list parens after FROM are not a subquery source.
		{"SELECT a FROM ('x','y')", "", false},
		// FROM inside a single-quoted literal is shielded.
		{"SELECT 'a FROM b' AS s FROM (SELECT 1)", "SELECT 1", true},
	}
	for _, tc := range tests {
		got, ok := leftmostFromSubquery(tc.query)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("leftmostFromSubquery(%q) = (%q, %v), want (%q, %v)",
				tc.query, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestInlineArgs(t *testing.T) {
	tests := []struct {
		query string
		args  []any
		want  string
	}{
		{"SELECT * FROM t WHERE a = ?", []any{int64(5)}, "SELECT * FROM t WHERE a = 5"},
		{"WHERE name = ?", []any{"up"}, "WHERE name = 'up'"},
		{"WHERE x = ? AND y = ?", []any{1.5, int64(2)}, "WHERE x = 1.5 AND y = 2"},
		// `?` inside a string literal is not a placeholder.
		{"WHERE s = 'a?b' AND c = ?", []any{int64(7)}, "WHERE s = 'a?b' AND c = 7"},
		// String arg with embedded quote is escaped.
		{"WHERE s = ?", []any{"a'b"}, `WHERE s = 'a\'b'`},
		// No args, no change.
		{"SELECT 1", nil, "SELECT 1"},
	}
	for _, tc := range tests {
		if got := inlineArgs(tc.query, tc.args); got != tc.want {
			t.Errorf("inlineArgs(%q, %#v) = %q, want %q", tc.query, tc.args, got, tc.want)
		}
	}
}

func TestParseSingleCount(t *testing.T) {
	body := `{"meta":[{"name":"count()","type":"UInt64"}],"data":[{"count()":42}],"rows":1}`
	n, err := parseSingleCount(body)
	if err != nil {
		t.Fatalf("parseSingleCount: %v", err)
	}
	if n != 42 {
		t.Errorf("count = %d, want 42", n)
	}

	// Empty data → 0, no error.
	n, err = parseSingleCount(`{"data":[],"rows":0}`)
	if err != nil || n != 0 {
		t.Errorf("empty data: got (%d, %v), want (0, nil)", n, err)
	}
}
