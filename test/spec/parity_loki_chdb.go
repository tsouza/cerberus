//go:build chdb_agpl_oracle

// Package spec — the Loki half of the parity layer.
//
// This file is the ONLY thing in package spec that reaches the AGPLv3
// Loki engine, and it is compiled only under the synthetic
// `chdb_agpl_oracle` tag that CI sets alongside `chdb` and `agpl_oracle`
// (see .github/workflows/chdb.yml's roundtrip matrix). parity_chdb.go
// reaches it through a nil-by-default function variable, so the plain
// `chdb` build configuration links no AGPL code at all and a
// Loki-enrolled fixture in a lane without the tag fails loudly instead
// of being silently unchecked.
//
// # What the reference can see, and what it cannot
//
// Upstream's in-process querier (logql.NewMockQuerier) processes every
// entry with `labels.EmptyLabels()` for structured metadata, so entry
// StructuredMetadata is DISCARDED before the pipeline ever runs. A
// fixture whose seed populates LogAttributes — cerberus's
// structured-metadata carrier — would therefore have the two engines
// answering over different data.
//
// [readSeededStreams] refuses such a fixture with a named error rather
// than translating a subset of the row and comparing anyway. A quiet
// subset comparison is the exact hollow green the parity layer exists to
// eliminate: it would run, pass, and prove nothing about the columns it
// dropped.
//
// SeverityText is not refused. It reaches an answer only through
// `detected_level` (and its grouping alias `level`), so an answer that does
// not depend on the level agrees in full, and one that does disagrees: a
// metric series that carries the label, a stage or grouping that reads it.
// compareLogStreams sets the label aside in a log answer, and only when it
// is the whole difference.
package spec

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/logql/lsyntax"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/logql"
)

func init() { lokiParityEvaluator = evaluateLokiParity }

// logsTable is the single table a LogQL fixture's seed populates. LogQL
// has one source relation, unlike PromQL's per-type metric tables, so the
// reader names it directly rather than unioning a set.
const logsTable = "otel_logs"

// Column names in the OTel-CH logs layout that this reader understands.
// They are spelled here rather than imported from internal/schema on
// purpose: an oracle that took its column names from the system under
// test would agree with it about the layout by construction, and the
// disjointness gate in test/regression rejects the import outright.
// colResourceAttributes is shared with the metrics reader in
// parity_chdb.go, which spells it out for the same reason and is compiled
// into every lane this file is compiled into.
const (
	colTimestamp     = "Timestamp"
	colBody          = "Body"
	colLogAttributes = "LogAttributes"
	colSeverityText  = "SeverityText"
)

// evaluateLokiParity answers q with the real upstream Loki engine over
// the rows the seed actually landed in chDB: samples for a metric query,
// streams for a log query.
func evaluateLokiParity(
	t *testing.T, db *sql.DB, c *Case, q parityQuery,
) (lokiReference, error) {
	t.Helper()

	// Whether the query is a LOG query is decided by the upstream parser,
	// the same classification the engine makes when it picks which answer
	// shape to build.
	isLog, err := oracle.IsLogQuery(q.Expr)
	if err != nil {
		return lokiReference{}, parityRefusal(refusalReferenceRejectedQuery, fmt.Errorf("fixture %s: %w", c.Name, err))
	}

	selected, err := oracle.SelectorLabelNames(q.Expr)
	if err != nil {
		return lokiReference{}, fmt.Errorf("fixture %s: %w", c.Name, err)
	}
	streams, err := readSeededStreams(db, selected)
	if err != nil {
		return lokiReference{}, err
	}
	if len(streams) == 0 {
		// A query that reads a stream selector and seeds zero streams for
		// it is not a broken fixture: the seed is deliberately empty, and no
		// reference answer computed from zero input rows can ever be
		// distinguished from any other — the comparison is structurally
		// vacuous, permanently, whatever cerberus answers. That is
		// [parityRefusal], the category [exemptionVerdict] accepts as
		// evidence that a `vacuous-empty-input` exemption remains live, and
		// the same classification evaluatePrometheusParity gives the
		// identical structural fact on the PromQL side. A parse failure
		// inspecting the expression stays unclassified: a broken inspector
		// must not be able to manufacture liveness for a stale exemption.
		reads, rerr := logqlExprReadsStreams(q.Expr)
		if rerr != nil {
			return lokiReference{}, fmt.Errorf("fixture %s: %w", c.Name, rerr)
		}
		if reads {
			return lokiReference{}, parityRefusal(refusalEmptySeedForSelector, fmt.Errorf(
				"fixture %s: seed produced no readable streams, so the reference engine would "+
					"trivially agree with any answer", c.Name,
			))
		}
	}

	if isLog {
		ref, err := evaluateLokiLogParity(t, c, streams, q.Expr)
		if err != nil {
			return lokiReference{}, err
		}
		readsLevel, err := logQueryReads(q.Expr, detectedLevelLabel)
		if err != nil {
			return lokiReference{}, fmt.Errorf("fixture %s: %w", c.Name, err)
		}
		return lokiReference{streams: ref, logQuery: true, readsLevel: readsLevel}, nil
	}

	got, err := oracle.Evaluate(t, streams, oracle.Query{
		Expr:  q.Expr,
		Start: q.Start,
		End:   q.End,
		Step:  q.Step,
	})
	if err != nil {
		return lokiReference{}, classifyLokiEvaluationError(err)
	}

	out := make([]referenceSample, 0, len(got))
	for _, r := range got {
		out = append(out, referenceSample{Labels: r.Labels, TMillis: r.TMillis, Value: r.Value})
	}
	return lokiReference{samples: out}, nil
}

// evaluateLokiLogParity answers the log query expr over streams, reading
// the window the fixture's lowering read.
//
// A fixture with `start:` and `end:` is lowered over the half-open window
// [start, end), the window Loki's querier applies to a log query. One with
// neither is lowered with no time bound at all, so the reference reads
// every seeded entry: its window runs from the earliest seeded entry to
// just past the latest.
func evaluateLokiLogParity(t *testing.T, c *Case, streams []oracle.Stream, expr string) ([]referenceStream, error) {
	t.Helper()

	start, end, _, err := c.WindowSections()
	if err != nil {
		return nil, fmt.Errorf("fixture %s: %w", c.Name, err)
	}
	switch {
	case start.IsZero() && end.IsZero():
		start, end = seededEntrySpan(streams)
	case start.IsZero() || end.IsZero():
		return nil, fmt.Errorf("fixture %s: %w", c.Name, errNoLogWindow)
	}

	got, err := oracle.EvaluateLogs(t, streams, oracle.LogQuery{Expr: expr, Start: start, End: end})
	if err != nil {
		return nil, classifyLokiEvaluationError(err)
	}
	out := make([]referenceStream, 0, len(got))
	for _, s := range got {
		entries := make([]referenceEntry, 0, len(s.Entries))
		for _, e := range s.Entries {
			entries = append(entries, referenceEntry{TNanos: e.TNanos, Line: e.Line, Metadata: map[string]string{}})
		}
		out = append(out, referenceStream{Labels: s.Labels, Entries: entries})
	}
	return out, nil
}

// errNoLogWindow is returned for a log fixture that declares only one end
// of its window: the lowering reads such a window as unbounded on the
// missing side, which no half-open reference window can express.
var errNoLogWindow = errors.New("a log fixture declares both `start:` and `end:` or neither")

// seededEntrySpan is the smallest half-open window holding every entry of
// streams, which holds at least one entry.
func seededEntrySpan(streams []oracle.Stream) (start, end time.Time) {
	first, last := int64(math.MaxInt64), int64(math.MinInt64)
	for _, s := range streams {
		for _, e := range s.Entries {
			first, last = min(first, e.TNanos), max(last, e.TNanos)
		}
	}
	return time.Unix(0, first).UTC(), time.Unix(0, last+1).UTC()
}

// classifyLokiEvaluationError names the refusal an evaluation error proves.
// ErrReferenceEvaluation (the real Loki engine's own Exec failing on a
// well-formed query) is upstream telling us no comparable answer exists for
// this seed and query — that IS the obstacle a `parity_exempt:` fixture
// claims, so it counts as refusal evidence the exemption remains live, not a
// broken checker. Any other evaluation error (a query-construction failure,
// say) stays unclassified and fails the liveness check loudly.
func classifyLokiEvaluationError(err error) error {
	if errors.Is(err, oracle.ErrReferenceEvaluation) {
		return parityRefusal(refusalReferenceEvaluation, err)
	}
	return err
}

// readSeededStreams reads the seeded rows back OUT of chDB and groups
// them into reference-engine streams.
//
// Reading back rather than re-parsing the `seed:` text is deliberate: it
// shows the oracle the data as it ACTUALLY LANDED — after DEFAULTs, after
// coercion — instead of as the SQL claims it will land. Otherwise a
// disagreement about what the seed means would be invisible to exactly
// the check meant to find disagreements.
//
// selected are the label names the query's stream selectors match on, which
// decide the top-level columns that are shown as stream labels
// ([streamLabelColumns]). A row with structured metadata is refused
// ([rejectStructuredMetadata]).
func readSeededStreams(db *sql.DB, selected []string) ([]oracle.Stream, error) {
	present, err := logsTableColumns(db)
	if err != nil {
		return nil, err
	}
	for _, required := range []string{colTimestamp, colBody, colResourceAttributes} {
		if !present[required] {
			return nil, parityRefusal(refusalSeedNotStreams, fmt.Errorf(
				"fixture seeds %s without a %s column, so its rows cannot be expressed as Loki "+
					"streams (label set, timestamp, line). This fixture cannot be parity-checked "+
					"against the Loki engine", logsTable, required,
			))
		}
	}

	// The Map column round-trips through toJSONString because chdb-go's
	// native Map scan panics inside parquet-go (see roundtrip.go).
	projection := []string{
		"toUnixTimestamp64Nano(`" + colTimestamp + "`)",
		"`" + colBody + "`",
		"toJSONString(`" + colResourceAttributes + "`)",
	}
	if present[colLogAttributes] {
		projection = append(projection, "toJSONString(`"+colLogAttributes+"`)")
	} else {
		projection = append(projection, "'"+emptyMapJSON+"'")
	}
	hoisted := streamLabelColumns(selected, present)
	for _, h := range hoisted {
		// The exporter leaves a column it has no value for at its type's
		// default, which is an absent label rather than an empty one.
		projection = append(projection,
			"if(`"+h.column+"` = defaultValueOfArgumentType(`"+h.column+"`), '', toString(`"+h.column+"`))")
	}

	//nolint:gosec // every fragment comes from the constants above, not from fixture text.
	query := "SELECT " + strings.Join(projection, ", ") +
		" FROM `" + logsTable + "` ORDER BY `" + colTimestamp + "`"
	rows, err := db.Query(query)
	if err != nil {
		return nil, fmt.Errorf("read seeded rows back: %w", err)
	}
	defer func() { _ = rows.Close() }()

	byKey := map[string]*oracle.Stream{}
	for rows.Next() {
		var tsNanos int64
		var body, attrsJSON, metadataJSON string
		hoistedVals := make([]string, len(hoisted))
		dest := []any{&tsNanos, &body, &attrsJSON, &metadataJSON}
		for i := range hoistedVals {
			dest = append(dest, &hoistedVals[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scan seeded row: %w", err)
		}
		if err := rejectStructuredMetadata(metadataJSON); err != nil {
			return nil, err
		}

		lbls, err := labelsFromResourceAttributes(attrsJSON)
		if err != nil {
			return nil, err
		}
		for i, h := range hoisted {
			if hoistedVals[i] == "" {
				continue
			}
			if err := setStreamLabel(lbls, h.label, hoistedVals[i]); err != nil {
				return nil, fmt.Errorf("column %s: %w", h.column, err)
			}
		}
		key := labelKey(lbls)
		s, ok := byKey[key]
		if !ok {
			s = &oracle.Stream{Labels: lbls}
			byKey[key] = s
		}
		s.Entries = append(s.Entries, oracle.Entry{TNanos: tsNanos, Line: body})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read seeded rows back: %w", err)
	}

	out := make([]oracle.Stream, 0, len(byKey))
	for _, s := range byKey {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		return labelKey(out[i].Labels) < labelKey(out[j].Labels)
	})
	return out, nil
}

// emptyMapJSON is what `toJSONString` renders an empty CH Map as. A
// column holding it carries no information, so it is not an obstacle to
// parity.
const emptyMapJSON = "{}"

// rejectStructuredMetadata fails a fixture whose seed carries structured
// metadata (LogAttributes), which the reference engine cannot be shown.
//
// This is not a scope knob and there is no way to wave it through: the
// data is genuinely unreachable from upstream's in-process querier, so a
// comparison over the remaining columns would be a comparison of two
// different questions.
func rejectStructuredMetadata(value string) error {
	if value == "" || value == emptyMapJSON {
		return nil
	}
	return parityRefusal(refusalOpaqueColumn, fmt.Errorf(
		"seeded rows carry a non-empty %s (%q), which the reference engine cannot observe: "+
			"upstream's in-process querier processes every entry with an EMPTY structured-metadata "+
			"label set. Comparing the two answers would compare two different questions, so this "+
			"fixture cannot be enrolled against the Loki oracle",
		colLogAttributes, value,
	))
}

// streamLabelColumn is one top-level column shown to the reference as a
// stream label.
type streamLabelColumn struct {
	label, column string
}

// labelServiceName is the stream label Loki's OTLP ingestion stores the
// `service.name` resource attribute under.
const labelServiceName = "service_name"

// topLevelLabelColumns maps each label name a selector can read a top-level
// column of the OTel-CH logs layout by to that column. The column names are
// the exporter's.
//
// The table is spelled here, not read from internal/logql, for the reason
// the column names above are: a lowering that resolves one of these labels
// to the wrong column must disagree with it.
var topLevelLabelColumns = map[string]string{
	labelServiceName: "ServiceName",
	"ServiceName":    "ServiceName",
	"SeverityText":   colSeverityText,
	"SeverityNumber": "SeverityNumber",
	"ScopeName":      "ScopeName",
	"ScopeVersion":   "ScopeVersion",
	"EventName":      "EventName",
	"TraceId":        "TraceId",
	"SpanId":         "SpanId",
	"TraceFlags":     "TraceFlags",
}

// streamLabelColumns is the top-level columns, among those the seed
// declares, that are shown to the reference as stream labels: ServiceName
// always, and any other when a stream selector names it.
//
// ServiceName is what Loki does. Its OTLP ingestion makes `service.name` an
// index label of every stream (pkg/loghttp/push/otlp_config.go's
// DefaultOTLPResourceAttributesAsIndexLabels), and that is the attribute the
// exporter copies into the column.
//
// The others depart from it. Loki stores a record's trace id, span id,
// flags, severity and scope as structured metadata (push/otlp.go), under
// names of its own (`trace_id`), so `{TraceId="abc"}` selects nothing there
// and the in-process querier could not be shown the value anyway. Cerberus
// accepts these names in a selector, and the question worth asking the
// reference is what Loki answers when the selected value is a stream label.
// A column no selector names stays hidden: Loki has it on no stream.
//
// One answer differs under this rule by design. `{job="api", TraceId!="x"}`
// makes the reference answer the stream with its TraceId, while cerberus
// adds the label only for a matcher that requires a value.
func streamLabelColumns(selected []string, present map[string]bool) []streamLabelColumn {
	var out []streamLabelColumn
	selected = append([]string{labelServiceName}, selected...)
	for _, label := range slices.Compact(slices.Sorted(slices.Values(selected))) {
		if col, ok := topLevelLabelColumns[label]; ok && present[col] {
			out = append(out, streamLabelColumn{label: label, column: col})
		}
	}
	return out
}

// labelsFromResourceAttributes builds the reference-engine stream label
// set of one seeded row's resource attributes, named as Loki's OTLP
// ingestion stores them ([oracle.StreamLabelName]).
func labelsFromResourceAttributes(attrsJSON string) (map[string]string, error) {
	out := map[string]string{}
	trimmed := strings.TrimSpace(attrsJSON)
	if trimmed == "" || trimmed == emptyMapJSON {
		return out, nil
	}
	var attrs map[string]string
	if err := json.Unmarshal([]byte(trimmed), &attrs); err != nil {
		return nil, fmt.Errorf("decode %s %q: %w", colResourceAttributes, attrsJSON, err)
	}
	for attr, value := range attrs {
		name, err := oracle.StreamLabelName(attr)
		if err != nil {
			return nil, err
		}
		if err := setStreamLabel(out, name, value); err != nil {
			return nil, fmt.Errorf("%s %q: %w", colResourceAttributes, attrsJSON, err)
		}
	}
	return out, nil
}

// setStreamLabel sets one stream label, refusing a row that stores two
// different values under one label name. Which of them Loki would keep
// depends on the order the attributes arrived in, which the table does not
// record, so there is no stream to show the reference.
func setStreamLabel(lbls map[string]string, name, value string) error {
	if had, ok := lbls[name]; ok && had != value {
		return fmt.Errorf("the row stores both %q and %q under the stream label %q", had, value, name)
	}
	lbls[name] = value
	return nil
}

// logsTableColumns reports which columns the fixture's seed DDL actually
// declared. Seeds declare only the columns their own query needs, so the
// reader adapts to the table in front of it rather than assuming the full
// OTel-CH layout.
func logsTableColumns(db *sql.DB) (map[string]bool, error) {
	rows, err := db.Query(
		"SELECT name FROM system.columns WHERE database = currentDatabase() AND table = ?",
		logsTable,
	)
	if err != nil {
		return nil, fmt.Errorf("read %s column list: %w", logsTable, err)
	}
	defer func() { _ = rows.Close() }()

	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan %s column name: %w", logsTable, err)
		}
		out[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read %s column list: %w", logsTable, err)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf(
			"seed created no %s table, so there is nothing for the reference engine to read",
			logsTable,
		)
	}
	return out, nil
}

// logqlExprReadsStreams is the LogQL analogue of parity_chdb.go's
// exprReadsSeries: it reports whether the expression reads any LOG
// SELECTOR, and so whether a zero-stream seed is missing data the query
// needs or is the query's own correct, data-independent input.
//
// `42` and `vector(3)` are the two shapes that read nothing, plus a
// binary operation both of whose legs read nothing — and the parser folds
// a literal-literal binop into a single literal before this ever sees it
// (see mustNewBinOpExpr's "no binop has two literal legs" invariant), so
// the recursion is a completeness measure rather than a live case.
//
// Every OTHER shape is reported as reading streams. Defaulting that way
// is the safe direction: an unrecognised expression keeps the hard
// failure above, so a new LogQL construct cannot quietly acquire an
// empty-seed exemption by not being listed here.
//
// The parser is cerberus's own lsyntax, the same one the lowering under
// test uses, exactly as exprReadsSeries uses promparse. That is not the
// oracle agreeing with itself: this decides only WHETHER to run the
// reference engine, never what the reference answers.
func logqlExprReadsStreams(expr string) (bool, error) {
	parsed, err := lsyntax.ParseExpr(expr)
	if err != nil {
		return false, fmt.Errorf("parse LogQL expression %q: %w", expr, err)
	}
	return logqlNodeReadsStreams(parsed), nil
}

// logQueryReads reports whether the log query expr reads the value of label:
// a stream matcher on it, a stage that needs its value (a filter, a
// template, a rename), or a `drop` or `keep` that tests it. A bare
// `drop label` removes the label whatever its value, so it reads nothing.
//
// Which labels a stage needs is upstream's own answer
// ([oracle.StageLabelNames]). Upstream reports none for `drop` and `keep`,
// so their matchers are read from cerberus's parse; like
// [logqlExprReadsStreams], this only classifies the query.
func logQueryReads(expr, label string) (bool, error) {
	selected, err := oracle.SelectorLabelNames(expr)
	if err != nil {
		return false, err
	}
	needed, err := oracle.StageLabelNames(expr)
	if err != nil {
		return false, err
	}
	if slices.Contains(selected, label) || slices.Contains(needed, label) {
		return true, nil
	}
	parsed, err := lsyntax.ParseExpr(expr)
	if err != nil {
		return false, fmt.Errorf("parse LogQL expression %q: %w", expr, err)
	}
	pipeline, ok := parsed.(*lsyntax.PipelineExpr)
	if !ok {
		return false, nil
	}
	return slices.ContainsFunc(pipeline.MultiStages, func(stage lsyntax.StageExpr) bool {
		var entries []lsyntax.NamedLabelMatcher
		switch s := stage.(type) {
		case *lsyntax.DropLabelsExpr:
			entries = s.Matchers()
		case *lsyntax.KeepLabelsExpr:
			entries = s.Matchers()
		}
		return slices.ContainsFunc(entries, func(e lsyntax.NamedLabelMatcher) bool {
			return e.Matcher != nil && e.Matcher.Name == label
		})
	}), nil
}

func logqlNodeReadsStreams(e lsyntax.Expr) bool {
	switch v := e.(type) {
	case *lsyntax.LiteralExpr, *lsyntax.VectorExpr:
		return false
	case *lsyntax.BinOpExpr:
		return logqlNodeReadsStreams(v.SampleExpr) || logqlNodeReadsStreams(v.RHS)
	default:
		return true
	}
}
