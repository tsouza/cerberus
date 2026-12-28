package logql

import (
	"slices"

	"github.com/prometheus/prometheus/model/labels"

	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// DetectedLevelLabel is the synthesized label name Loki 3.x exposes for
// the "detected" log level — a normalised, lower-case severity drawn
// from the record's structured-metadata `detected_level` label or the
// record's `severity_text` / OTel `SeverityText` field.
//
// `level` is Loki's documented short alias — `pkg/distributor/field_detection.go`
// treats `level`, `LEVEL`, `Level`, `severity`, `SEVERITY`, `Severity`,
// `lvl`, `LVL`, and `Lvl` as the source labels detection scans. Once
// detection settles, downstream consumers see both `detected_level` and
// `level` referring to the same normalised value. Cerberus mirrors the
// alias surface here so a user query that uses `by (level)` /
// `without (level)` resolves against the synthesized SeverityText-derived
// expression rather than collapsing every record into an empty-value
// group (since cerberus's ResourceAttributes map has no bare `level` key).
//
// Upstream Loki's reference derivation
// (`github.com/grafana/loki/pkg/distributor/field_detection.go::extractLogLevel`)
// is layered:
//
//  1. If the record's StructuredMetadata already carries `detected_level`,
//     pass it through (after a lowercase normalise).
//  2. Else if a stream/structured-metadata label matching one of the
//     configured "level fields" (`level`, `severity`, `severity_text`, …)
//     exists, normalise that.
//  3. Else inspect the log line itself — try JSON/logfmt parsing first,
//     then fall back to a keyword scan (ERROR / WARN / INFO / DEBUG /
//     TRACE / FATAL / CRITICAL with word-boundary awareness).
//
// Cerberus emits a CH `multiIf(...)` precedence cascade (see
// [detectedLevelSourceExpr]) that covers steps (1) and (2): the
// structured-metadata `detected_level` key wins, then the allowed
// level/severity keys ([allowedLevelFields]) in the LogAttributes map,
// then the dedicated OTel `SeverityText` column as the terminal source.
// The resolved value is normalised to Loki's canonical lowercase set
// ([normaliseLevelExpr]); an all-empty resolution maps to `unknown`,
// matching reference Loki's `constants.LogLevelUnknown` stamping.
//
// The content-scan path (step 3 — JSON / logfmt / keyword scan against
// the log Body) remains out of scope: it would require parsing the
// (arbitrarily large) line body inside the level expression, where the
// OTel-CH model already routes a record's level into SeverityText or a
// structured-metadata key at ingest. A record whose level lives only in
// the body text maps to `unknown` here, where a reference Loki with
// content discovery enabled would refine it.
const (
	// DetectedLevelLabel is the name of the synthesized level label,
	// reference Loki's constants.LevelLabel.
	DetectedLevelLabel = "detected_level"
	// levelLabelAlias is the short alias Loki accepts as equivalent to
	// `detected_level` once severity detection settles. The aggregation
	// grouping path (by/without) routes both forms through the same
	// SeverityText-derived expression so a query that uses either form
	// returns the same series set. Label-filter / stream-selector matchers
	// keep the literal-key semantics so a `| logfmt | level="error"`
	// pipeline still resolves `level` against the parser-extracted map.
	levelLabelAlias = "level"
)

// isDetectedLevelLabel reports whether a matcher name targets the
// synthesized `detected_level` label by its canonical name. Label-filter
// and stream-selector matchers use this to route ONLY the
// `detected_level` form through the SeverityText-derived expression —
// the `level` short alias keeps the literal-key path so parser-extracted
// `level` (from `| logfmt`, `| json`, etc.) still resolves through
// labelsExpr.
func isDetectedLevelLabel(name string) bool {
	return name == DetectedLevelLabel
}

// isDetectedLevelGroupingLabel reports whether `name` references the
// synthesized severity dimension in an aggregation `by(...)` / `without(...)`
// clause. Both `detected_level` and its `level` short alias resolve here
// because the downstream identity map (Project + RangeWindow) carries
// only the canonical `detected_level` key — never a raw `level` —
// regardless of whether the user wrote one form or the other. Matchers
// take the stricter [isDetectedLevelLabel] path because parser stages
// produce a real `level` key in the labels map that should win over
// the synthesized expression.
func isDetectedLevelGroupingLabel(name string) bool {
	return name == DetectedLevelLabel || name == levelLabelAlias
}

// allowedLevelFields is the structured-metadata key set cerberus scans
// for a log level before falling back to the dedicated SeverityText
// column. It is the OTel-relevant subset of reference Loki's
// `validation.DefaultAllowedLevelFields` (pkg/validation/limits.go): a
// record whose LogAttributes map carries any of these keys with a
// non-empty value resolves `detected_level` from that value
// (normalised), matching the distributor-side `extractLogLevel`
// precedence (pkg/distributor/field_detection.go).
//
// Upstream's full list also enumerates pure case variants (`LEVEL`,
// `Level`, `Lvl`, `Severity`, …). Those are dropped here on purpose:
// OTel structured metadata reaches the OTel-CH LogAttributes map after
// the collector's attribute processing, where level/severity keys are
// conventionally lowercase, and `normaliseLevelExpr` is already
// case-insensitive on the VALUE (it lowercases before matching). Adding
// a dozen case-variant KEY probes would multiply the per-query map
// lookups (and the emitted SQL size) for cases OTel-CH data doesn't
// produce. `SeverityText` is upstream's final map key too; cerberus
// resolves it from the dedicated column instead, as the terminal branch
// of [detectedLevelSourceExpr].
var allowedLevelFields = []string{
	"level",
	"log.level",
	"severity",
	"severity_text",
}

// detectedLevelExpr returns the chplan expression that computes the
// synthesized `detected_level` value for the current row. The source
// value is resolved with reference Loki's `extractLogLevel` precedence
// (see [detectedLevelSourceExpr]) and then normalised to Loki's
// canonical lowercase level set via [normaliseLevelExpr]'s `multiIf(...)`
// chain:
//
//	multiIf(
//	  lower(src) IN ('trace', 'trc'),                 'trace',
//	  lower(src) IN ('debug', 'dbg'),                 'debug',
//	  lower(src) IN ('info', 'inf', 'information'),   'info',
//	  lower(src) IN ('warn', 'wrn', 'warning'),       'warn',
//	  lower(src) IN ('error', 'err'),                 'error',
//	  lower(src) =  'critical',                        'critical',
//	  lower(src) =  'fatal',                           'fatal',
//	  lower(src))
//
// Inputs that don't match any group fall through to the lowercased
// original — matching upstream `normalizeLogLevel`'s default branch.
// An empty resolved source maps to `unknown` (see [normaliseLevelExpr]).
//
// chplan's typed `Expr` surface has no IN frag; the IN clauses above
// are encoded as left-folded OR-chains of equality comparisons. The
// emitted SQL is byte-identical to a hand-written `multiIf(... OR ...,
// ..., ... OR ...)` expression.
func detectedLevelExpr(s schema.Logs) chplan.Expr {
	return normaliseLevelExpr(detectedLevelSourceExpr(s))
}

// detectedLevelSourceExpr resolves the raw (pre-normalisation) log-level
// source string for the current row, mirroring reference Loki's
// `extractLogLevel` precedence (pkg/distributor/field_detection.go):
//
//  1. `LogAttributes['detected_level']` — an upstream processor already
//     stamped the canonical key, pass it through.
//  2. The first non-empty allowed level field
//     ([allowedLevelFields] — `level` / `severity` / `lvl` / …) present
//     in the LogAttributes (structured-metadata) map.
//  3. The dedicated `SeverityText` column — the OTLP `severity_text`
//     field, which reference Loki's OTLP push handler lands as
//     structured metadata and which sits in its DefaultAllowedLevelFields.
//  4. The dedicated `SeverityNumber` column, mapped through the OTLP
//     severity ranges ([severityNumberLevelExpr]) — the OTLP
//     `severity_number` field, which reference Loki lands as
//     `__otlp_severity_number__` structured metadata and consults only
//     once no textual level field is present
//     (detectLogLevelFromLogEntry). A record with `SeverityNumber=17`
//     and an empty `SeverityText` is `error` upstream; before this arm it
//     was `unknown` here.
//
// The shape is a `multiIf(...)` cascade that returns the first non-empty
// candidate; an all-empty row yields `”`, which [normaliseLevelExpr]
// maps to `unknown`. When the schema carries no structured-metadata
// column (custom-schema opt-out, `AttributesColumn == ""`) the cascade
// collapses to the two dedicated columns; when it carries no severity
// number column either, to the bare `SeverityText` column.
//
// Why this matters: production OTel pipelines that route a `level` /
// `severity` structured-metadata attribute (without populating the
// dedicated SeverityText column) previously collapsed to
// `detected_level="unknown"` because cerberus only read SeverityText.
// Reference Loki resolves those records' level from the structured-
// metadata field — this cascade restores that parity.
func detectedLevelSourceExpr(s schema.Logs) chplan.Expr {
	severity := chplan.Expr(&chplan.ColumnRef{Name: s.SeverityColumn})
	if s.SeverityNumberColumn != "" {
		// SeverityText first, the number only when the text is empty —
		// upstream's allowed level fields (severity_text among them) come
		// before its severity-number fallback.
		severity = &chplan.FuncCall{Fn: chplan.FnMultiIf, Args: []chplan.Expr{
			&chplan.Binary{Op: chplan.OpNe, Left: severity, Right: &chplan.LitString{V: ""}},
			severity,
			severityNumberLevelExpr(&chplan.ColumnRef{Name: s.SeverityNumberColumn}),
		}}
	}
	if s.AttributesColumn == "" {
		return severity
	}

	// Each candidate contributes a (LogAttributes[key] != '', LogAttributes[key])
	// pair to the multiIf cascade. The detected_level key leads, then the
	// allowed level fields, then SeverityText as the final fallback branch.
	// The keys are Loki/OTLP-convention structured-metadata names stored
	// verbatim — NOT OTel dotted resource attributes — so a plain
	// MapAccess (no dotted-form fallback) is the correct, lean lookup.
	keys := make([]string, 0, len(allowedLevelFields)+1)
	keys = append(keys, DetectedLevelLabel)
	keys = append(keys, allowedLevelFields...)

	attrCol := &chplan.ColumnRef{Name: s.AttributesColumn}
	args := make([]chplan.Expr, 0, len(keys)*2+1)
	for _, key := range keys {
		lookup := &chplan.MapAccess{Map: attrCol, Key: &chplan.LitString{V: key}}
		args = append(
			args,
			&chplan.Binary{Op: chplan.OpNe, Left: lookup, Right: &chplan.LitString{V: ""}},
			lookup,
		)
	}
	// Final fallback: the dedicated severity columns.
	args = append(args, severity)
	return &chplan.FuncCall{Fn: chplan.FnMultiIf, Args: args}
}

// OTLP severity-number range ceilings (the data model's
// SeverityNumber field: 1-4 TRACE, 5-8 DEBUG, 9-12 INFO, 13-16 WARN,
// 17-20 ERROR, 21-24 FATAL; 0 is UNSPECIFIED), the boundaries reference
// Loki's detectLogLevelFromLogEntry compares against
// (plog.SeverityNumberTrace4 … SeverityNumberFatal4).
const (
	otlpSeverityNumberUnspecified = 0
	otlpSeverityNumberTrace4      = 4
	otlpSeverityNumberDebug4      = 8
	otlpSeverityNumberInfo4       = 12
	otlpSeverityNumberWarn4       = 16
	otlpSeverityNumberError4      = 20
	otlpSeverityNumberFatal4      = 24
)

// severityNumberLevelExpr maps the numeric OTLP severity column onto
// Loki's canonical level strings exactly as reference Loki's
// detectLogLevelFromLogEntry does: 0 (unspecified) and anything past
// FATAL4 yield `”` — which [normaliseLevelExpr] maps to `unknown` — and
// every other value resolves by its range ceiling. The strings it yields
// are already canonical, so they pass through normaliseLevelExpr's
// grouping unchanged.
func severityNumberLevelExpr(number chplan.Expr) chplan.Expr {
	ceiling := func(n int64) chplan.Expr {
		return &chplan.Binary{Op: chplan.OpLe, Left: number, Right: &chplan.LitInt{V: n}}
	}
	return &chplan.FuncCall{Fn: chplan.FnMultiIf, Args: []chplan.Expr{
		&chplan.Binary{Op: chplan.OpLe, Left: number, Right: &chplan.LitInt{V: otlpSeverityNumberUnspecified}}, &chplan.LitString{V: ""},
		ceiling(otlpSeverityNumberTrace4), &chplan.LitString{V: "trace"},
		ceiling(otlpSeverityNumberDebug4), &chplan.LitString{V: "debug"},
		ceiling(otlpSeverityNumberInfo4), &chplan.LitString{V: "info"},
		ceiling(otlpSeverityNumberWarn4), &chplan.LitString{V: "warn"},
		ceiling(otlpSeverityNumberError4), &chplan.LitString{V: "error"},
		ceiling(otlpSeverityNumberFatal4), &chplan.LitString{V: "fatal"},
		&chplan.LitString{V: ""},
	}}
}

// normaliseLevelExpr returns a CH `multiIf(...)` chain that maps the
// case-insensitive forms upstream Loki accepts (`err`/`error`,
// `warn`/`wrn`/`warning`, `inf`/`info`/`information`, `dbg`/`debug`,
// `trc`/`trace`, `critical`, `fatal`) onto Loki's canonical lowercase
// level strings. Non-empty inputs that don't match any group fall
// through UNCHANGED, case and all: upstream `normalizeLogLevel`
// (pkg/distributor/field_detection.go) matches its variants with
// `bytes.EqualFold` — case-insensitively — but its default branch is
// `return level`, the caller's own string, with the comment "Return the
// original value if it doesn't match any known level". So a
// `SeverityText` of `NOTICE` shows up as `detected_level="NOTICE"` on a
// reference Loki, not `notice`; only the seven KNOWN families are
// lowercased, because their canonical spellings
// (pkg/util/constants/levels.go) are lowercase to begin with.
//
// An EMPTY input maps to `unknown`: reference Loki's level detection
// (pkg/distributor/field_detection.go — default-on via the
// `discover_log_levels` limit) stamps `detected_level` as structured
// metadata on EVERY ingested record, falling back to
// `constants.LogLevelUnknown` ("unknown") when nothing detectable
// exists. A record whose OTel SeverityText is empty therefore shows
// `detected_level="unknown"` on any reference Loki deployment — the
// k3d crawl pinned this on the Logs Drilldown labels tab, where the
// `detected_level` breakdown rendered "No data" for filelog-collected
// rows (no SeverityText) because cerberus dropped the key instead of
// emitting `unknown` (run 27327766381). Reference Loki's
// content-scan fallback (JSON / logfmt / keyword scan of the line
// itself) remains out of scope — see the package comment at the top
// of this file — so a severity-free row whose BODY carries a level
// keyword maps to `unknown` here where a reference Loki with content
// discovery would refine it.
func normaliseLevelExpr(value chplan.Expr) chplan.Expr {
	lowerValue := &chplan.FuncCall{
		Fn:   chplan.FnLower,
		Args: []chplan.Expr{value},
	}

	args := make([]chplan.Expr, 0, (len(levelNormalizationGroups)+1)*2+1)
	// Empty severity first — reference Loki stamps "unknown" when no
	// level is detectable (constants.LogLevelUnknown), it never leaves
	// the label absent or empty.
	args = append(
		args,
		&chplan.Binary{Op: chplan.OpEq, Left: lowerValue, Right: &chplan.LitString{V: ""}},
		&chplan.LitString{V: unknownLevel},
	)
	for _, g := range levelNormalizationGroups {
		args = append(args, anyEqual(lowerValue, g.variants), &chplan.LitString{V: g.canonical})
	}
	// Default branch — pass the ORIGINAL through, case preserved. That
	// is upstream Loki's `default: return level`; matching is folded
	// (the comparisons above all read `lowerValue`), the fallthrough is
	// not.
	args = append(args, value)

	return &chplan.FuncCall{Fn: chplan.FnMultiIf, Args: args}
}

// lowerASCII lowercases the ASCII letters of s and leaves every other
// byte as it is, as ClickHouse's `lower` does.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// unknownLevel is the level reference Loki stamps on a record with no
// detectable level (constants.LogLevelUnknown).
const unknownLevel = "unknown"

// levelNormalizationGroup pairs the input-variant spellings upstream
// Loki's `normalizeLogLevel` accepts with the canonical lowercase level
// string they map to.
type levelNormalizationGroup struct {
	variants  []string
	canonical string
}

// levelNormalizationGroups is the single source of truth for the
// variant→canonical mapping, order matching upstream Loki's
// `normalizeLogLevel` switch: trace / debug / info / warn / error /
// critical / fatal. Shared by [normaliseLevelExpr] (the SQL `multiIf`
// cascade) and [NormalizeDetectedLevel] (the plain-Go equivalent) so the
// two derivations can't drift apart.
var levelNormalizationGroups = []levelNormalizationGroup{
	{[]string{"trace", "trc"}, "trace"},
	{[]string{"debug", "dbg"}, "debug"},
	{[]string{"info", "inf", "information"}, "info"},
	{[]string{"warn", "wrn", "warning"}, "warn"},
	{[]string{"error", "err"}, "error"},
	{[]string{"critical"}, "critical"},
	{[]string{"fatal"}, "fatal"},
}

// NormalizeDetectedLevel maps a raw severity/level string to Loki's
// canonical lowercase level set entirely in Go — the string-typed
// counterpart to [normaliseLevelExpr]'s SQL `multiIf` cascade, built from
// the same [levelNormalizationGroups] table so the two can't diverge.
//
// An empty input maps to `"unknown"`, matching reference Loki's
// `constants.LogLevelUnknown` stamping (see [normaliseLevelExpr]'s doc
// comment). A non-empty input that matches none of the known variants
// falls through UNCHANGED — upstream `normalizeLogLevel` folds case
// only to MATCH (`bytes.EqualFold`) and returns the caller's own string
// from its default branch. The fold is ASCII-only, as ClickHouse's
// `lower` and upstream's `bytes.EqualFold` against ASCII variants are:
// `İNFO` is no spelling of `info`.
//
// Used by `/loki/api/v1/patterns` (internal/api/loki/patterns.go) to
// bucket pattern mining per detected level: that handler resolves each
// row's SeverityText once in Go rather than pushing a chplan expression
// through the optimizer/emit pipeline for a value it already has in
// hand.
func NormalizeDetectedLevel(raw string) string {
	lower := lowerASCII(raw)
	if lower == "" {
		return unknownLevel
	}
	for _, g := range levelNormalizationGroups {
		if slices.Contains(g.variants, lower) {
			return g.canonical
		}
	}
	return raw
}

// anyEqual returns a left-folded OR-chain of `expr = variant`
// comparisons. Single-variant groups short-circuit to a plain
// `expr = variant`.
func anyEqual(expr chplan.Expr, variants []string) chplan.Expr {
	var out chplan.Expr
	for _, v := range variants {
		eq := &chplan.Binary{
			Op:    chplan.OpEq,
			Left:  expr,
			Right: &chplan.LitString{V: v},
		}
		if out == nil {
			out = eq
			continue
		}
		out = &chplan.Binary{Op: chplan.OpOr, Left: out, Right: eq}
	}
	return out
}

// levelEqualsExpr returns a predicate over source, a level source
// [detectedLevelSourceExpr] resolves, that holds exactly when
// [normaliseLevelExpr] of source equals one of levels, and reads source
// no more than twice whatever the number of levels. The normalisation
// yields a level from a source that lowercases to one of the level's
// variants, from an empty source when the level is `unknown`, and from
// source itself when it lowercases to no variant at all, so the
// predicate is the OR of those cases:
//
//	has([variants of each level…, '' for unknown], lower(source))
//	OR has([each level that lowercases to no variant…], source)
//
// A level the normalisation never yields — an uppercase variant, a
// non-canonical variant such as `warning`, the empty string — matches no
// row.
func levelEqualsExpr(source chplan.Expr, levels ...string) chplan.Expr {
	var folded, verbatim []chplan.Expr
	for _, level := range levels {
		isVariant := false
		for _, g := range levelNormalizationGroups {
			if g.canonical == level {
				for _, v := range g.variants {
					folded = append(folded, &chplan.LitString{V: v})
				}
			}
			isVariant = isVariant || slices.Contains(g.variants, lowerASCII(level))
		}
		if level == unknownLevel {
			folded = append(folded, &chplan.LitString{V: ""})
		}
		if level != "" && !isVariant {
			verbatim = append(verbatim, &chplan.LitString{V: level})
		}
	}
	var cases []chplan.Expr
	if len(folded) > 0 {
		cases = append(cases, lowerIsOneOf(source, folded))
	}
	if len(verbatim) > 0 {
		cases = append(cases, &chplan.FuncCall{Fn: chplan.FnArrayHas, Args: []chplan.Expr{&chplan.FuncCall{Fn: chplan.FnArray, Args: verbatim}, source}})
	}
	switch len(cases) {
	case 0:
		return &chplan.LitBool{V: false}
	case 1:
		return cases[0]
	}
	return &chplan.Binary{Op: chplan.OpOr, Left: cases[0], Right: cases[1]}
}

// levelMatchesExpr returns a predicate over source, a level source
// [detectedLevelSourceExpr] resolves, that holds exactly when m — a
// `detected_level=~` or `detected_level!~` matcher — matches
// [normaliseLevelExpr] of source. The normalisation yields a canonical
// level from a source that lowercases to one of its variants, `unknown`
// from an empty source, and source itself from any other, so the
// predicate decides the first two at plan time, with m's own matching
// over each canonical level, and leaves only the third to the regex:
//
//	has([variants of each level m matches…, '' when m matches unknown], lower(source))
//	OR (NOT has([every variant…, ''], lower(source)) AND source =~ m)
func levelMatchesExpr(source chplan.Expr, m *labels.Matcher) chplan.Expr {
	matched := []chplan.Expr{}
	known := []chplan.Expr{&chplan.LitString{V: ""}}
	if m.Matches(unknownLevel) {
		matched = append(matched, &chplan.LitString{V: ""})
	}
	for _, g := range levelNormalizationGroups {
		for _, v := range g.variants {
			known = append(known, &chplan.LitString{V: v})
			if m.Matches(g.canonical) {
				matched = append(matched, &chplan.LitString{V: v})
			}
		}
	}
	op := chplan.OpMatch
	if m.Type == labels.MatchNotRegexp {
		op = chplan.OpNotMatch
	}
	passedThrough := &chplan.Binary{
		Op:    chplan.OpAnd,
		Left:  notExpr(lowerIsOneOf(source, known)),
		Right: &chplan.Binary{Op: op, Left: source, Right: &chplan.LitString{V: m.Value}},
	}
	if len(matched) == 0 {
		return passedThrough
	}
	return &chplan.Binary{Op: chplan.OpOr, Left: lowerIsOneOf(source, matched), Right: passedThrough}
}

// levelSourceMatches is the predicate that m, a `detected_level` matcher,
// matches the level [normaliseLevelExpr] gives source.
func levelSourceMatches(source chplan.Expr, m *labels.Matcher) chplan.Expr {
	switch m.Type {
	case labels.MatchEqual:
		return levelEqualsExpr(source, m.Value)
	case labels.MatchNotEqual:
		return notExpr(levelEqualsExpr(source, m.Value))
	}
	return levelMatchesExpr(source, m)
}

// lowerIsOneOf returns `has([set…], lower(source))`.
func lowerIsOneOf(source chplan.Expr, set []chplan.Expr) chplan.Expr {
	lowerSource := &chplan.FuncCall{Fn: chplan.FnLower, Args: []chplan.Expr{source}}
	return &chplan.FuncCall{Fn: chplan.FnArrayHas, Args: []chplan.Expr{&chplan.FuncCall{Fn: chplan.FnArray, Args: set}, lowerSource}}
}

// withDetectedLevel wraps a labels-map expression so the result carries
// the synthesized `detected_level` key whenever the row's SeverityText
// is non-empty. The emitted shape is
//
//	mapConcat(
//	    <baseLabels>,
//	    mapFilter((k, v) -> v != '', map('detected_level', multiIf(...))))
//
// The synthesized value is never empty — rows without severity
// metadata map to `unknown`, mirroring reference Loki's distributor-
// side stamping (see [normaliseLevelExpr]) — so the `mapFilter` never
// drops the `detected_level` entry itself; it remains for the
// outer-by top-level columns [withDetectedLevelAndColumns] folds into
// the same synthesized map, whose `toString(...)` values CAN be empty
// on rows that don't populate the column.
//
// `levelValue` is the projected value expression the caller obtained
// from [detectedLevelIdentityExpr]; a nil value means the query's
// pipeline removes `detected_level` from the output label set on every
// row, and the key is left out of the synthesized map entirely.
//
// Used by both the log-stream projection ([lowerLogQuery], where the
// surfaced label splits the streams response into one Stream per
// detected_level) and the bare range-aggregation
// projection (lowerRangeAggregation when no by/without grouping, where
// the augmented identity drives the RangeWindow GROUP BY to emit one
// series per detected_level).
func withDetectedLevel(s schema.Logs, baseLabels, levelValue chplan.Expr) chplan.Expr {
	return withDetectedLevelAndColumns(s, baseLabels, levelValue, nil, nil)
}

// withDetectedLevelAndColumns is the column-aware companion of
// [withDetectedLevel]: it augments the identity map with the
// synthesised `detected_level` key AND with one synthesised key per
// top-level OTel-CH scalar column (SeverityText, ServiceName, ...)
// named in `outerByLabels`. The outer-by-labels list comes from
// [lowerCtx.OuterByLabels] — i.e. the by-clause of the enclosing
// vector aggregation, threaded down so the inner identity exposes
// exactly the top-level columns the outer aggregate needs.
//
// The map shape becomes
//
//	mapConcat(
//	    <baseLabels>,
//	    mapFilter((k, v) -> v != '',
//	        map('detected_level', multiIf(...),
//	            '<col1>',         toString(<col1>),
//	            '<col2>',         toString(<col2>),
//	            ...)))
//
// `toString` coerces non-String top-level columns (SeverityNumber,
// TraceFlags) into the Map(String, String) value slot. String-typed
// columns are already string-shaped so the coercion is a no-op the
// emitter elides. `mapFilter` drops empty entries the same way it
// does for `detected_level`, so a row with an empty severity column
// doesn't gain a spurious `{SeverityText:""}` key.
//
// When `outerByLabels` is empty the function behaves identically to
// the original [withDetectedLevel] — bare `rate({}[5m])` and other
// no-outer-grouping queries keep their lean identity map.
//
// A nil `levelValue` drops the `detected_level` pair from the
// synthesized map (the query's `| drop` / `| keep` projection removes
// the label on every row — see [detectedLevelIdentityExpr]). When that
// leaves nothing to synthesize at all, the base labels are returned
// untouched so the plan carries no vestigial `mapConcat(base, map())`.
func withDetectedLevelAndColumns(s schema.Logs, baseLabels, levelValue chplan.Expr, outerByLabels []string, parsedLabels chplan.Expr) chplan.Expr {
	var args []chplan.Expr
	if levelValue != nil {
		args = append(args, &chplan.LitString{V: DetectedLevelLabel}, levelValue)
	}
	for _, col := range topLevelColumnsReferencedBy(outerByLabels, s) {
		args = append(
			args,
			&chplan.LitString{V: col},
			&chplan.FuncCall{
				Fn:   chplan.FnToString,
				Args: []chplan.Expr{topLevelColumnRef(col)},
			},
		)
	}
	// Non-top-level outer-by keys (e.g. an OTel structured-metadata
	// attribute like `query_kind`) are inflated into the synthesized
	// identity map so the post-RangeWindow outer aggregation
	// ([levelAwareGroupKey]) can read them back from the
	// ResourceAttributes-aliased identity column. Each value resolves
	// with the parsed > structured-metadata > stream precedence
	// [structuredOrStreamLookupOnMap] applies — without this inflation a
	// `sum by (query_kind) (count_over_time({...}[5m]))` collapses every
	// row into one `{query_kind:""}` series because `query_kind` lives in
	// LogAttributes, not in the bare ResourceAttributes identity base
	// (task #59). The enclosing `mapFilter((k, v) -> v != '')` drops the
	// key on rows where neither map carries it, so a stream-only or
	// absent key keeps its prior (empty-dropped) shape.
	//
	// `parsedLabels` carries the pipeline's parser-merged labels map so a
	// key a parser stage extracted (`sum by (category) (count_over_time(
	// {...} | json [5m]))`) resolves from the extraction rather than from
	// the two raw columns, which never carry it. It must be a plain
	// column reference — the row stage defines the merge as a column of
	// its own ([mergedLabelsColumn]) — because the merge itself contains
	// lambdas and ClickHouse rejects a lambda whose source map is built
	// by another lambda. A nil value means the pipeline has no parser
	// stage to consult, and the two raw columns are the whole story.
	for _, key := range structuredOuterByKeys(outerByLabels, s) {
		value := structuredOrStreamLookup(s, key)
		if parsedLabels != nil {
			value = structuredOrStreamLookupOnMap(s, parsedLabels, key)
		}
		args = append(args, &chplan.LitString{V: key}, value)
	}
	if len(args) == 0 {
		return baseLabels
	}
	synthMap := &chplan.FuncCall{Fn: chplan.FnMap, Args: args}
	filtered := &chplan.FuncCall{
		Fn: chplan.FnMapFilter,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{"k", "v"},
				Body: &chplan.Binary{
					Op:    chplan.OpNe,
					Left:  &chplan.BareIdent{Name: "v"},
					Right: &chplan.LitString{V: ""},
				},
			},
			synthMap,
		},
	}
	return &chplan.FuncCall{
		Fn:   chplan.FnMapMerge,
		Args: []chplan.Expr{baseLabels, filtered},
	}
}

// structuredMetadataExpr returns the chplan expression that surfaces
// metadata, a log row's structured-metadata map, as Loki structured
// metadata — the third element of each `[ts, line, {metadata}]` value
// tuple in a streams response. metadata is the OTel-CH LogAttributes map
// and, in a `categorize-labels` query, that map with the synthesized
// detected_level set over it, or the level alone on a schema without
// LogAttributes ([lowerLogQuery]). The shape is
//
//	toJSONString(mapFilter((k, v) -> v != '', <metadata>))
//
// Empty-valued entries are dropped so a row that doesn't populate a given
// attribute doesn't advertise an empty column — mirroring reference
// Loki, which only attaches structured-metadata keys that carry a value.
// The keys are stored verbatim (Loki/OTLP-convention names like
// `duration` / `read_bytes` / `query_id`), already matching the
// structured-metadata grammar, so no per-key normalisation runs here;
// the handler normalises on the way out alongside the stream labels.
//
// The filtered map is rendered to a JSON object string via `toJSONString`
// rather than projected as a raw `Map(String, String)`. A native Map
// column scans cleanly on prod ClickHouse (clickhouse-go) but the chDB
// probe lane (chdb-go's Parquet wire format) cannot cast a Map into a Go
// `map[string]string` — see internal/chclient/chdb_probe_test.go, which
// pins this exact shim. `toJSONString` returns a plain `String` that
// BOTH backends scan; the cursor json.Unmarshal's it back into a map.
func structuredMetadataExpr(metadata chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnToJSONString,
		Args: []chplan.Expr{
			&chplan.FuncCall{
				Fn: chplan.FnMapFilter,
				Args: []chplan.Expr{
					&chplan.Lambda{
						Params: []string{"k", "v"},
						Body: &chplan.Binary{
							Op:    chplan.OpNe,
							Left:  &chplan.BareIdent{Name: "v"},
							Right: &chplan.LitString{V: ""},
						},
					},
					metadata,
				},
			},
		},
	}
}

// detectedLevelIdentityExpr returns the value expression the
// synthesized `detected_level` identity key carries for `expr`, given
// level, the row's detected level, or nil when the query must not
// surface the label at all.
//
// Reference Loki stamps `detected_level` as STRUCTURED METADATA at
// ingest (`pkg/distributor/field_detection.go::extractLogLevel`, default-on
// via the `discover_log_levels` limit), so by the time a query's
// pipeline runs the label is an ordinary member of the record's label
// set — one a `| drop` / `| keep` stage projects exactly like any
// other. Cerberus synthesizes the key instead of reading it off a
// column, and splices it into the identity map AFTER
// [narrowIdentityByProjection] has filtered the real map entries, so
// the projection is applied to the synthesized VALUE — see
// [projectSyntheticLabelValue] for the three outcomes and why an empty
// value is equivalent to a filtered-out key.
//
// The detection sources cerberus mirrors (from the same upstream
// function) are:
//
//  1. Stream / structured-metadata label named `detected_level` /
//     `level` / `severity` / `severity_text` / …
//  2. Parser-stage extraction (`| logfmt`, `| json`, `| regexp ...`,
//     `| pattern ...`, `| unpack`) that surfaces a `level` key from the
//     log line's structured payload.
//  3. Content scan over the log line (JSON / logfmt / keyword scan
//     for ERROR / WARN / INFO / DEBUG / TRACE / FATAL / CRITICAL).
//
// Cerberus's [detectedLevelSourceExpr] covers (1) and (2); (3) stays
// out of scope (see this file's package comment), resolving to
// `unknown`. Every log row therefore carries a non-empty derived value,
// which is why the gate is otherwise permissive: a query that never
// names the label still gets it, because reference Loki splits the
// response into one Stream per detected_level even for bare selectors,
// line filters, and label filters on unrelated keys. The earlier
// restrictive gate (surface only when the user named
// `detected_level` / `level`) is what caused the loki-compat
// `fast/basic-selectors.yaml` stream-identity regressions.
//
// Pipe stages with parser-extracted `level` keys (`| logfmt`,
// `| json`, `| regexp ...`, `| pattern ...`, `| label_format ...`)
// keep going through their existing label-filter-context lookups —
// see [isDetectedLevelLabel] vs [isDetectedLevelGroupingLabel] for
// the matcher / grouping split. The synthesized key coexists with any
// parser-derived keys in the output label map (Loki's reference
// response carries both when applicable).
func detectedLevelIdentityExpr(expr syntax.Expr, level chplan.Expr) chplan.Expr {
	return projectSyntheticLabelValue(expr, DetectedLevelLabel, func() chplan.Expr { return level })
}

// Column aliases a range aggregation's row stage defines for the
// synthesized level: the raw source [detectedLevelSourceExpr] resolves,
// the normalised value, and the normalised value with the pipeline's
// `| drop` / `| keep` projection applied.
const (
	levelSourceAlias    = chplan.LogLevelSourceAlias
	detectedLevelAlias  = chplan.DetectedLevelAlias
	projectedLevelAlias = "_logql_projected_level"
)

// defineDetectedLevel defines the synthesized `detected_level` value —
// [detectedLevelExpr] — as columns of rows and returns references to the
// source and to the normalised level.
//
// The source cascade is defined first and the normalisation reads it as
// a column: [normaliseLevelExpr] compares the lowercased source against
// every level variant and falls through to the source itself, so an
// inline source would be repeated once per comparison. The normalised
// value is defined in turn because a range aggregation reads it from
// several positions — every `detected_level` label filter, the series
// identity, both arms of the error bypass, one entry per `by (...)`
// label. Both columns read only raw log columns, so the stage defines
// them ahead of the pipeline and every stage can read them.
//
// Both are defined as values a log query's sort does not carry
// ([rowLayers.defineWide]): when a filter reads the level, the level is
// computed again above the limit from the raw columns the sort passes on,
// for the rows it returns. Carried through the sort, the computed level
// makes ClickHouse read its map-subcolumn inputs for every row the filters
// keep rather than for the returned rows alone.
func defineDetectedLevel(rows *rowLayers, s schema.Logs) (source, level chplan.Expr) {
	source = rows.defineWide(levelSourceAlias, detectedLevelSourceExpr(s))
	return source, rows.defineWide(detectedLevelAlias, normaliseLevelExpr(source))
}

// projectedLevelColumn applies the pipeline's `| drop` / `| keep`
// projection to level, the column [defineDetectedLevel] returned, and
// returns a function yielding the value the series identity reads, or
// nil when the pipeline removes the label on every row. A projection
// that changes the value is defined as a column of rows of its own.
func projectedLevelColumn(rows *rowLayers, level chplan.Expr, pipeline syntax.Expr) func() chplan.Expr {
	value := detectedLevelIdentityExpr(pipeline, level)
	if value == nil {
		return func() chplan.Expr { return nil }
	}
	projected := rows.define(projectedLevelAlias, value)
	return func() chplan.Expr { return projected }
}
