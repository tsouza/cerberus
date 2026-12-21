//go:build chdb

// Package spec — the log-stream half of the Loki parity comparison.
//
// A LogQL LOG query answers with lines grouped into streams, not with
// samples. Cerberus's lowering projects one row per line —
// (Line, Attributes, TimeUnix, Metadata) — and the reference engine
// answers with Loki's streams: a label set and the (timestamp, line)
// entries under it. The two carry the same data grouped differently, so
// this file groups cerberus's rows into streams by their label set and
// compares each stream's entries with the reference's as a multiset.
package spec

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"
)

// The column names cerberus projects for each field of a log row, beside
// [colAttributes] and [colTimeUnix], which name the same fields here as in
// a Sample.
const (
	colLine     = "Line"
	colMetadata = "Metadata"
)

// detectedLevelLabel is the label cerberus synthesises on every log row
// from the row's severity. Loki produces it at ingestion, in a
// level-discovery step the reference's in-process querier never runs, so
// it never appears on the reference side.
const detectedLevelLabel = "detected_level"

// lokiReference is the Loki oracle's answer to one fixture: samples for a
// metric query, streams for a log query. Which one the reference built is
// the upstream parser's decision, so the evaluator reports it rather than
// the caller guessing it from the projection.
type lokiReference struct {
	samples  []referenceSample
	streams  []referenceStream
	logQuery bool
}

// referenceStream is one stream of a log answer: its label set and the
// entries answered under it.
type referenceStream struct {
	Labels  map[string]string
	Entries []referenceEntry
}

// referenceEntry is one line of a log answer. Metadata is the entry's
// structured metadata, empty when the answer carries none.
type referenceEntry struct {
	TNanos   int64
	Line     string
	Metadata map[string]string
}

// String renders the entry for a disagreement report.
func (e referenceEntry) String() string {
	ts := time.Unix(0, e.TNanos).UTC().Format(time.RFC3339Nano)
	if len(e.Metadata) == 0 {
		return fmt.Sprintf("%s %q", ts, e.Line)
	}
	return fmt.Sprintf("%s %q metadata{%s}", ts, e.Line, labelKey(e.Metadata))
}

// key is the entry's identity in a stream's multiset of entries.
func (e referenceEntry) key() string {
	return fmt.Sprintf("%020d\x00%s\x00%s", e.TNanos, e.Line, labelKey(e.Metadata))
}

// logRowColumns is where each field of a log row sits inside one
// `expected_rows:` row, or -1 for an optional field the projection does
// not carry.
type logRowColumns struct {
	line, attrs, ts, metadata int
}

// locateLogRowColumns maps a log query's projection onto the fields of a
// log row. Line, Attributes and TimeUnix are required: without them there
// is no line, no stream and no timestamp to compare. Metadata is optional,
// because a projection that carries none answers every entry with empty
// structured metadata.
func locateLogRowColumns(cols []string) (logRowColumns, error) {
	lc := logRowColumns{line: -1, attrs: -1, ts: -1, metadata: -1}
	for i, col := range cols {
		switch col {
		case colLine:
			lc.line = i
		case colAttributes:
			lc.attrs = i
		case colTimeUnix:
			lc.ts = i
		case colMetadata:
			lc.metadata = i
		}
	}
	if lc.line < 0 || lc.attrs < 0 || lc.ts < 0 {
		return lc, fmt.Errorf(
			"projection (%s) of a log query carries no %s, %s and %s columns, so its rows are not "+
				"log lines the reference's streams can be compared with",
			strings.Join(cols, ", "), colLine, colAttributes, colTimeUnix,
		)
	}
	return lc, nil
}

// arity is the number of columns a row must have for every located field
// to be in range.
func (lc logRowColumns) arity() int {
	return max(lc.line, lc.attrs, lc.ts, lc.metadata) + 1
}

// logStreamsOfExpectedRows groups cerberus's `expected_rows:` into streams
// by their label set, the same grouping Loki gives a log answer.
func logStreamsOfExpectedRows(rt *RoundTripSections, lc logRowColumns) ([]referenceStream, error) {
	byKey := map[string]*referenceStream{}
	for i, row := range rt.ExpectedRows {
		if got, want := len(row), lc.arity(); got < want {
			return nil, fmt.Errorf(
				"expected_rows[%d] has %d column(s), too few for the log row this fixture "+
					"projects, whose fields reach column %d", i, got, want,
			)
		}
		line, err := recordedLine(row[lc.line], i)
		if err != nil {
			return nil, err
		}
		attrs, err := rowAttrs(row[lc.attrs], i)
		if err != nil {
			return nil, err
		}
		ts, err := rowTimeNanos(row[lc.ts], i)
		if err != nil {
			return nil, err
		}
		metadata := map[string]string{}
		if lc.metadata >= 0 {
			if metadata, err = rowMetadata(row[lc.metadata], i); err != nil {
				return nil, err
			}
		}
		key := labelKey(attrs)
		s, ok := byKey[key]
		if !ok {
			s = &referenceStream{Labels: attrs}
			byKey[key] = s
		}
		s.Entries = append(s.Entries, referenceEntry{TNanos: ts, Line: line, Metadata: metadata})
	}
	out := make([]referenceStream, 0, len(byKey))
	for _, key := range slices.Sorted(maps.Keys(byKey)) {
		out = append(out, *byKey[key])
	}
	return out, nil
}

// recordedLine reads a log row's Line cell. The round trip records a line
// that parses as a JSON object or array as the decoded value (DecodeCell),
// so such a line is read back as its canonical JSON encoding, the form
// [canonicalLine] gives the reference's line too.
func recordedLine(cell any, row int) (string, error) {
	if s, ok := cell.(string); ok {
		return s, nil
	}
	switch cell.(type) {
	case map[string]any, []any:
		raw, err := json.Marshal(cell)
		if err != nil {
			return "", fmt.Errorf("expected_rows[%d].%s: %w", row, colLine, err)
		}
		return string(raw), nil
	}
	return "", fmt.Errorf("expected_rows[%d].%s is %T, want a string or a decoded JSON line", row, colLine, cell)
}

// canonicalLine renders a reference line the way the round trip records
// cerberus's: decoded as DecodeCell decodes a String cell, then, when that
// yields a JSON value rather than the line itself, as its canonical JSON
// encoding. The two lines therefore compare equal exactly when the round
// trip would have recorded them identically.
func canonicalLine(line string, rawStrings bool) (string, error) {
	decoded := DecodeCell(line, rawStrings)
	if s, ok := decoded.(string); ok {
		return s, nil
	}
	raw, err := json.Marshal(decoded)
	if err != nil {
		return "", fmt.Errorf("re-encode reference line %q: %w", line, err)
	}
	return string(raw), nil
}

// canonicalReferenceLines returns reference with every line in the form
// [canonicalLine] gives it.
func canonicalReferenceLines(reference []referenceStream, rawStrings bool) ([]referenceStream, error) {
	out := make([]referenceStream, 0, len(reference))
	for _, s := range reference {
		entries := make([]referenceEntry, 0, len(s.Entries))
		for _, e := range s.Entries {
			line, err := canonicalLine(e.Line, rawStrings)
			if err != nil {
				return nil, err
			}
			e.Line = line
			entries = append(entries, e)
		}
		out = append(out, referenceStream{Labels: s.Labels, Entries: entries})
	}
	return out, nil
}

// rowTimeNanos reads a log row's TimeUnix cell, the RFC3339 rendering of
// a DateTime64 column, at nanosecond precision.
func rowTimeNanos(cell any, row int) (int64, error) {
	s, ok := cell.(string)
	if !ok {
		return 0, fmt.Errorf("expected_rows[%d].%s is %T, want an RFC3339 string", row, colTimeUnix, cell)
	}
	ts, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0, fmt.Errorf("expected_rows[%d].%s %q: %w", row, colTimeUnix, s, err)
	}
	return ts.UnixNano(), nil
}

// rowMetadata reads a log row's Metadata cell: the structured metadata the
// lowering renders through toJSONString, decoded either as the object the
// round trip records or as the JSON text itself.
func rowMetadata(cell any, row int) (map[string]string, error) {
	if s, ok := cell.(string); ok {
		var decoded map[string]any
		if err := json.Unmarshal([]byte(s), &decoded); err != nil {
			return nil, fmt.Errorf("expected_rows[%d].%s %q: %w", row, colMetadata, s, err)
		}
		cell = decoded
	}
	m, ok := cell.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected_rows[%d].%s is %T, want an object", row, colMetadata, cell)
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("expected_rows[%d].%s[%q] is %T, want string", row, colMetadata, k, v)
		}
		out[k] = s
	}
	return out, nil
}

// compareLogStreams compares cerberus's log rows, grouped into streams by
// label set, with the reference's streams: the same set of label sets, and
// under each one the same multiset of (timestamp, line, structured
// metadata) entries. The reference carries no structured metadata, so an
// entry cerberus answers with metadata disagrees.
//
// The `detected_level` label is the one axis the reference cannot carry
// (see [ScopeExceptDetectedLevel]). A fixture compared in full whose
// answers differ by that label alone gets a refusal naming the scope, and
// a fixture declaring the scope is compared with the label set aside only
// when that is the whole difference: a scope declared on an answer that
// agrees in full, or on one whose rows do not all carry the label, is an
// error, so the scope cannot narrow any other comparison.
func compareLogStreams(c *Case, p *Parity, rt *RoundTripSections, cols []string, reference []referenceStream) error {
	if p.Scope != ScopeFull && p.Scope != ScopeExceptDetectedLevel {
		return fmt.Errorf("fixture %s declares `scope: %s`, which does not apply to a LogQL log query", c.Name, p.Scope)
	}
	lc, err := locateLogRowColumns(cols)
	if err != nil {
		return err
	}
	cerberus, err := logStreamsOfExpectedRows(rt, lc)
	if err != nil {
		return err
	}
	if reference, err = canonicalReferenceLines(reference, rt.RawStrings); err != nil {
		return err
	}
	diffs := logStreamDifferences(reference, cerberus)
	declared := p.Scope == ScopeExceptDetectedLevel
	if len(diffs) == 0 {
		if declared {
			return fmt.Errorf(
				"fixture %s declares `scope: %s`, but its answer agrees with the reference in full; "+
					"compare it in full", c.Name, ScopeExceptDetectedLevel,
			)
		}
		return nil
	}
	report := strings.Join(diffs, "\n")
	if detectedLevelIsTheWholeDifference(reference, cerberus) {
		if declared {
			return nil
		}
		return parityRefusal(refusalSynthesizedDetectedLevel, fmt.Errorf(
			"fixture %s: the log answers differ only by the %q label cerberus synthesises on every "+
				"row, which the reference engine cannot carry; enrol the fixture with `scope: %s`:\n%s",
			c.Name, detectedLevelLabel, ScopeExceptDetectedLevel, report,
		))
	}
	return parityDisagreement(fmt.Errorf(
		"fixture %s: the log answers differ:\n%s\n"+
			"This is a real disagreement about the answer, not a golden to regenerate — there is no "+
			"update path for this check", c.Name, report,
	))
}

// detectedLevelIsTheWholeDifference reports whether the two log answers
// agree once the `detected_level` label is set aside, the reference carries
// it on no stream, and cerberus carries it on every one.
func detectedLevelIsTheWholeDifference(reference, cerberus []referenceStream) bool {
	carried := func(s referenceStream) bool { _, ok := s.Labels[detectedLevelLabel]; return ok }
	return !slices.ContainsFunc(reference, carried) &&
		!slices.ContainsFunc(cerberus, func(s referenceStream) bool { return !carried(s) }) &&
		len(logStreamDifferences(reference, withoutLabel(cerberus, detectedLevelLabel))) == 0
}

// logStreamDifferences lists every difference between two log answers:
// a stream only one side answers, and, under a label set both answer, an
// entry one side carries more often than the other.
func logStreamDifferences(reference, cerberus []referenceStream) []string {
	refByKey, cerbByKey := streamsByKey(reference), streamsByKey(cerberus)
	keys := slices.Sorted(maps.Keys(refByKey))
	for key := range cerbByKey {
		if _, ok := refByKey[key]; !ok {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)

	var diffs []string
	for _, key := range keys {
		ref, inRef := refByKey[key]
		cerb, inCerb := cerbByKey[key]
		switch {
		case !inCerb:
			diffs = append(diffs, fmt.Sprintf("  stream {%s}: only the reference answers it, with %v", key, ref))
		case !inRef:
			diffs = append(diffs, fmt.Sprintf("  stream {%s}: only cerberus answers it, with %v", key, cerb))
		default:
			diffs = append(diffs, entryDifferences(key, ref, cerb)...)
		}
	}
	return diffs
}

// streamsByKey indexes streams by label set, merging two streams that
// share one, so the comparison never depends on how either side split
// its answer.
func streamsByKey(streams []referenceStream) map[string][]referenceEntry {
	out := map[string][]referenceEntry{}
	for _, s := range streams {
		key := labelKey(s.Labels)
		out[key] = append(out[key], s.Entries...)
	}
	return out
}

// entryDifferences compares two streams' entries as multisets.
func entryDifferences(key string, reference, cerberus []referenceEntry) []string {
	counts := map[string]int{}
	byKey := map[string]referenceEntry{}
	for _, e := range reference {
		counts[e.key()]++
		byKey[e.key()] = e
	}
	for _, e := range cerberus {
		counts[e.key()]--
		byKey[e.key()] = e
	}
	var diffs []string
	for _, k := range slices.Sorted(maps.Keys(counts)) {
		switch n := counts[k]; {
		case n > 0:
			diffs = append(diffs, fmt.Sprintf("  stream {%s}: the reference answers %s %d more time(s) than cerberus", key, byKey[k], n))
		case n < 0:
			diffs = append(diffs, fmt.Sprintf("  stream {%s}: cerberus answers %s %d more time(s) than the reference", key, byKey[k], -n))
		}
	}
	return diffs
}

// withoutLabel returns streams with name removed from every label set.
func withoutLabel(streams []referenceStream, name string) []referenceStream {
	out := make([]referenceStream, 0, len(streams))
	for _, s := range streams {
		lbls := maps.Clone(s.Labels)
		delete(lbls, name)
		out = append(out, referenceStream{Labels: lbls, Entries: s.Entries})
	}
	return out
}

// errNoLogWindow is returned for a log fixture that declares only one end
// of its window: the lowering reads such a window as unbounded on the
// missing side, which no half-open reference window can express.
var errNoLogWindow = errors.New("a log fixture declares both `start:` and `end:` or neither")
