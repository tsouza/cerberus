//go:build chdb

package spec

import (
	"errors"
	"maps"
	"strings"
	"testing"
)

// logRowColumnsForTest is the projection a LogQL log query's lowering
// emits.
var logRowColumnsForTest = []string{colLine, colAttributes, colTimeUnix, colMetadata}

// logRow builds one row of a log answer.
func logRow(line string, labels map[string]any, ts string) []any {
	return []any{line, labels, ts, map[string]any{}}
}

// TestCompareLogStreams pins the log-stream comparator against a reference
// answer it agrees with and against the round trips that drop, change or
// move a line, and pins both directions of `scope: except-detected-level`.
func TestCompareLogStreams(t *testing.T) {
	const (
		t0 = "2026-01-01T00:00:00Z"
		t1 = "2026-01-01T00:00:00.000000001Z"
	)
	api := map[string]string{"job": "api"}
	web := map[string]string{"job": "web"}
	reference := []referenceStream{
		{Labels: api, Entries: []referenceEntry{{TNanos: 1_767_225_600_000_000_000, Line: "a", Metadata: map[string]string{}}, {TNanos: 1_767_225_600_000_000_001, Line: "b", Metadata: map[string]string{}}}},
		{Labels: web, Entries: []referenceEntry{{TNanos: 1_767_225_600_000_000_000, Line: "c", Metadata: map[string]string{}}}},
	}
	full := &Parity{Oracle: OracleLoki, Endpoint: EndpointRange, Scope: ScopeFull}
	exceptLevel := &Parity{Oracle: OracleLoki, Endpoint: EndpointRange, Scope: ScopeExceptDetectedLevel}
	apiRow := map[string]any{"job": "api"}
	webRow := map[string]any{"job": "web"}
	agreeing := [][]any{logRow("b", apiRow, t1), logRow("c", webRow, t0), logRow("a", apiRow, t0)}
	withLevel := func(rows [][]any) [][]any {
		out := make([][]any, 0, len(rows))
		for _, r := range rows {
			lbls := map[string]any{"detected_level": "unknown"}
			maps.Copy(lbls, r[1].(map[string]any))
			out = append(out, []any{r[0], lbls, r[2], r[3]})
		}
		return out
	}
	compare := func(p *Parity, rows [][]any) error {
		return compareLogStreams(&Case{Name: "synthetic"}, p, logRowColumnsForTest, rows, reference)
	}

	if err := compare(full, agreeing); err != nil {
		t.Fatalf("an agreeing round trip was rejected: %v", err)
	}
	for name, rows := range map[string][][]any{
		"a dropped line":              {logRow("b", apiRow, t1), logRow("c", webRow, t0)},
		"a changed line":              {logRow("b", apiRow, t1), logRow("c", webRow, t0), logRow("A", apiRow, t0)},
		"a line moved to a stream":    {logRow("b", apiRow, t1), logRow("c", webRow, t0), logRow("a", webRow, t0)},
		"a line at another timestamp": {logRow("b", apiRow, t1), logRow("c", webRow, t0), logRow("a", apiRow, t1)},
		"a repeated line":             {logRow("b", apiRow, t1), logRow("c", webRow, t0), logRow("a", apiRow, t0), logRow("a", apiRow, t0)},
		"structured metadata the reference does not carry": {
			logRow("b", apiRow, t1), logRow("c", webRow, t0), {"a", apiRow, t0, map[string]any{"k": "v"}},
		},
	} {
		for _, p := range []*Parity{full, exceptLevel} {
			r := rows
			if p == exceptLevel {
				r = withLevel(rows)
			}
			if err := compare(p, r); !errors.Is(err, errParityDisagreement) {
				t.Errorf("%s under scope %s: err = %v, want a disagreement", name, p.Scope, err)
			}
		}
	}

	t.Run("the synthesised level alone is a refusal naming the scope", func(t *testing.T) {
		err := compare(full, withLevel(agreeing))
		if class, ok := refusalClassOf(err); !ok || class != refusalSynthesizedDetectedLevel {
			t.Fatalf("err = %v, want the %s refusal", err, refusalSynthesizedDetectedLevel)
		}
		if !strings.Contains(err.Error(), ScopeExceptDetectedLevel) {
			t.Fatalf("refusal does not name the scope to enrol under: %v", err)
		}
	})
	t.Run("the declared scope sets the synthesised level aside", func(t *testing.T) {
		if err := compare(exceptLevel, withLevel(agreeing)); err != nil {
			t.Fatalf("err = %v, want agreement", err)
		}
	})
	t.Run("the scope declared on an answer that agrees in full is an error", func(t *testing.T) {
		if err := compare(exceptLevel, agreeing); err == nil || errors.Is(err, errParityRefusal) {
			t.Fatalf("err = %v, want an unclassified scope error", err)
		}
	})
	t.Run("the scope does not set the label aside on a row without it", func(t *testing.T) {
		rows := withLevel(agreeing)
		rows[1] = logRow("c", webRow, t0)
		if err := compare(exceptLevel, rows); !errors.Is(err, errParityDisagreement) {
			t.Fatalf("err = %v, want a disagreement", err)
		}
	})
	t.Run("the scope merges streams split only by the synthesised level", func(t *testing.T) {
		rows := [][]any{
			logRow("a", map[string]any{"job": "api", "detected_level": "info"}, t0),
			logRow("b", map[string]any{"job": "api", "detected_level": "error"}, t1),
			logRow("c", map[string]any{"job": "web", "detected_level": "unknown"}, t0),
		}
		if err := compare(exceptLevel, rows); err != nil {
			t.Fatalf("err = %v, want agreement once the level is set aside", err)
		}
		rows[1] = logRow("b", map[string]any{"job": "api", "detected_level": "error"}, t0)
		if err := compare(exceptLevel, rows); !errors.Is(err, errParityDisagreement) {
			t.Fatalf("a moved line in a merged stream: err = %v, want a disagreement", err)
		}
	})
	t.Run("a stored OTel key is compared under the name the handler answers", func(t *testing.T) {
		stored := []referenceStream{{Labels: map[string]string{"k8s_pod_name": "p1"}, Entries: reference[1].Entries}}
		row := func(key string) [][]any {
			return [][]any{logRow("c", map[string]any{key: "p1"}, t0)}
		}
		if err := compareLogStreams(&Case{Name: "synthetic"}, full, logRowColumnsForTest, row("k8s.pod.name"), stored); err != nil {
			t.Fatalf("err = %v, want agreement", err)
		}
		if err := compareLogStreams(&Case{Name: "synthetic"}, full, logRowColumnsForTest, row("k8s.pod.uid"), stored); !errors.Is(err, errParityDisagreement) {
			t.Fatalf("another attribute: err = %v, want a disagreement", err)
		}
	})
	t.Run("a detected_level-only refusal makes any exemption stale", func(t *testing.T) {
		refusal := compare(full, withLevel(agreeing))
		for _, reason := range ParityExemptReasons() {
			err := exemptionVerdict(&Case{Name: "synthetic"}, &ParityExempt{Reason: reason, Detail: "synthetic"}, full, refusal)
			if err == nil || !strings.Contains(err.Error(), "stale") || !strings.Contains(err.Error(), ScopeExceptDetectedLevel) {
				t.Errorf("%s: verdict = %v, want a stale exemption naming the scope", reason, err)
			}
		}
	})
	t.Run("two answers without a line are refused", func(t *testing.T) {
		for _, p := range []*Parity{full, exceptLevel} {
			err := compareLogStreams(&Case{Name: "synthetic"}, p, logRowColumnsForTest, nil, nil)
			if class, ok := refusalClassOf(err); !ok || class != refusalEmptyLogAnswer {
				t.Errorf("scope %s: err = %v, want the %s refusal", p.Scope, err, refusalEmptyLogAnswer)
			}
		}
		if err := compare(full, nil); !errors.Is(err, errParityDisagreement) {
			t.Fatalf("no row against a reference with lines: err = %v, want a disagreement", err)
		}
	})
	t.Run("a zero-bucket scope does not apply to a log query", func(t *testing.T) {
		zero := &Parity{Oracle: OracleLoki, Endpoint: EndpointRange, Scope: ScopeExceptZeroBucket}
		if err := compare(zero, agreeing); err == nil {
			t.Fatal("a log query accepted scope except-zero-bucket")
		}
	})
}

// TestCompareLogStreamsComparesJSONLinesByText pins that a JSON line is
// compared as the text it is: a line that decodes to the same value but is
// spelled differently disagrees.
func TestCompareLogStreamsComparesJSONLinesByText(t *testing.T) {
	const (
		ts   = "2026-01-01T00:00:00Z"
		line = `{"b": 1, "a":"x", "id":9007199254740993}`
	)
	reference := []referenceStream{{
		Labels:  map[string]string{"job": "api"},
		Entries: []referenceEntry{{TNanos: 1_767_225_600_000_000_000, Line: line, Metadata: map[string]string{}}},
	}}
	p := &Parity{Oracle: OracleLoki, Endpoint: EndpointRange, Scope: ScopeFull}
	compare := func(line string) error {
		rows := [][]any{logRow(line, map[string]any{"job": "api"}, ts)}
		return compareLogStreams(&Case{Name: "synthetic"}, p, logRowColumnsForTest, rows, reference)
	}
	if err := compare(line); err != nil {
		t.Fatalf("the reference's own line was rejected: %v", err)
	}
	for name, other := range map[string]string{
		"other spacing":       `{"b":1,"a":"x","id":9007199254740993}`,
		"another key order":   `{"a":"x", "b": 1, "id":9007199254740993}`,
		"a repeated key":      `{"b": 0, "b": 1, "a":"x", "id":9007199254740993}`,
		"a neighbour integer": `{"b": 1, "a":"x", "id":9007199254740992}`,
	} {
		if err := compare(other); !errors.Is(err, errParityDisagreement) {
			t.Errorf("%s: err = %v, want a disagreement", name, err)
		}
	}
}
