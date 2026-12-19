package loki

import (
	"maps"

	"github.com/buger/jsonparser"

	"github.com/tsouza/cerberus/internal/logql"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
)

// postProcessExtract returns the one per-row step a log query's rows
// still take after ClickHouse returns them: the `__error_details__` text
// of a `| unpack` stage (see [unpackParseDetailStep]). Every other stage
// — line filters, parsers, label filters, `| line_format`,
// `| label_format`, `| pattern`, `| decolorize`, `| drop`, `| keep` — is
// computed in the emitted SQL (internal/logql's lowerPipelineStages), so
// a log query and a metric query read the same answer. Nil means no step.
func postProcessExtract(expr syntax.Expr) lineTransform {
	pipe, ok := expr.(*syntax.PipelineExpr)
	if !ok {
		return nil
	}
	for _, st := range pipe.MultiStages {
		if lp, ok := st.(*syntax.LineParserExpr); ok && lp.Op == syntax.OpParserTypeUnpack {
			return unpackParseDetailStep
		}
	}
	return nil
}

// lineTransform is the per-row step shape: it takes the line, the row's
// nanosecond timestamp and the row's labels, and returns the line and
// labels to answer with. The step never drops a row.
type lineTransform func(line string, ts int64, labels map[string]string) (string, map[string]string)

// unpackParseDetailStep supplies the one part of `| unpack` that cannot
// be computed in SQL: the `__error_details__` text for a `{`-prefixed
// payload the Go JSON reader rejects.
//
// Everything else about the stage — which members become labels, the
// `_entry` gate that arms the extraction, the `_entry` line replacement,
// and the `__error__` marker itself — is modelled in the lowering
// (internal/logql/lower.go's unpackMergeLabels / unpackLineExpr), so it
// reaches metric-mode aggregation, which never runs a Go-side pass at
// all. This step deliberately does NOT recompute any of it: a second
// answer to "what does unpack extract" is exactly how the SQL side and
// the Go side drifted apart in the first place.
//
// The detail text is buger/jsonparser's own parse-position message —
// `{"a":"b"` yields "Value is array, but can't find closing ']' symbol",
// `{` yields "Malformed JSON error" — so it is a property of that
// reader's state machine rather than of the input, and no ClickHouse
// expression derives it. The SQL side stamps `__error__` for the same
// row and leaves the detail empty; this step fills it in on the paths
// that have a per-row Go pass.
//
// Returns a FRESH labels map so callers can treat the input as
// immutable, consistent with newLabelFormatStep.
func unpackParseDetailStep(line string, _ int64, labels map[string]string) (string, map[string]string) {
	if labels[syntax.ErrorLabel] != logql.JSONParserErrValue || labels[syntax.ErrorDetailsLabel] != "" {
		return line, labels
	}
	err := jsonparser.ObjectEach([]byte(line),
		func(_, _ []byte, _ jsonparser.ValueType, _ int) error { return nil })
	if err == nil {
		// ClickHouse's isValidJSON is stricter than jsonparser — it
		// rejects a trailing comma that jsonparser accepts — so the SQL
		// side can mark a row this reader parses happily. Upstream's
		// verdict is this reader's, so the marker comes back off.
		return line, withoutParserError(labels)
	}
	out := make(map[string]string, len(labels))
	maps.Copy(out, labels)
	out[syntax.ErrorDetailsLabel] = err.Error()
	return line, out
}

// withoutParserError returns a copy of labels with the JSON parser's
// error pair removed.
func withoutParserError(labels map[string]string) map[string]string {
	out := make(map[string]string, len(labels))
	for k, v := range labels {
		if k == syntax.ErrorLabel || k == syntax.ErrorDetailsLabel {
			continue
		}
		out[k] = v
	}
	return out
}

// duplicateSuffix matches Loki's `_extracted` suffix appended to
// parser-extracted labels that would otherwise shadow a stream label.
// See `loglib.duplicateSuffix` (unexported, kept in sync by name).
const duplicateSuffix = "_extracted"

// copyLabelMap returns a shallow copy of in so per-row mutations stay
// scoped to the result.
func copyLabelMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	maps.Copy(out, in)
	return out
}
