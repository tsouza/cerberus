package logql

import (
	"slices"

	"github.com/prometheus/prometheus/model/labels"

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
// outer-by top-level columns [pipelineRow.withDetectedLevelAndColumns] folds into
// the same synthesized map, whose `toString(...)` values CAN be empty
// on rows that don't populate the column.
//
// The level is what the pipeline left of it ([syntheticLabel.projected]);
// when the pipeline removes `detected_level` on every row, the key is left out
// of the synthesized map entirely.
//
// Used by the log-stream projection ([lowerLogQuery], where the surfaced
// label splits the streams response into one Stream per detected_level) and
// by an error sample's full label set ([errorBypassIdentityExpr]). labels is
// the pipeline's labels map, which holds a label a stage wrote.
func (r pipelineRow) withDetectedLevel(labels chplan.Expr) chplan.Expr {
	return r.withSynthesized(labels, r.entries(syntheticLabel.projected), r.synthesizesEmpty(), len(r.synthetic.matched) > 0)
}

// withMatchedLabels is [pipelineRow.withDetectedLevel] without the level.
func (r pipelineRow) withMatchedLabels(labels chplan.Expr) chplan.Expr {
	return r.withSynthesized(labels, r.matchedEntries(syntheticLabel.projected, 0), r.synthesizesEmpty(), true)
}

// withSeriesLabels is [pipelineRow.withDetectedLevel] for a series identity,
// which can lack a label a stage wrote to the labels map: each entry is the
// label at the end of the pipeline, whoever wrote it.
func (r pipelineRow) withSeriesLabels(identity chplan.Expr) chplan.Expr {
	return r.withSynthesized(identity, r.entries(r.seriesValue), r.synthesizesEmpty(), false)
}

// seriesValue is the synthetic label l at the end of the pipeline, whoever
// wrote it, or nil when no row has it.
func (r pipelineRow) seriesValue(l syntheticLabel) chplan.Expr {
	if l.inLabels {
		return l.lookup(r.labels)
	}
	return l.projected()
}

// entries is the map arguments of the matched labels and the level at value,
// without the labels value is nil for.
func (r pipelineRow) entries(value func(syntheticLabel) chplan.Expr) []chplan.Expr {
	const levelArgs = 2
	args := r.matchedEntries(value, levelArgs)
	if v := value(r.synthetic.level); v != nil {
		args = append(args, &chplan.LitString{V: r.synthetic.level.name}, v)
	}
	return args
}

// matchedEntries is [pipelineRow.entries] without the level, with room for
// spare more arguments.
func (r pipelineRow) matchedEntries(value func(syntheticLabel) chplan.Expr, spare int) []chplan.Expr {
	args := make([]chplan.Expr, 0, len(r.synthetic.matched)*2+spare)
	for _, l := range r.synthetic.matched {
		if v := value(l); v != nil {
			args = append(args, &chplan.LitString{V: l.name}, v)
		}
	}
	return args
}

// synthesizesEmpty reports whether a matched label or the level can be empty.
func (r pipelineRow) synthesizesEmpty() bool {
	return r.synthetic.level.mayBeEmpty() || slices.ContainsFunc(r.synthetic.matched, syntheticLabel.mayBeEmpty)
}

// withLevelColumn is r with what the pipeline left of the level defined as a
// column of rows, when the pipeline narrowed it: a series identity reads the
// level from several positions.
func (r pipelineRow) withLevelColumn(rows *rowLayers) pipelineRow {
	level := &r.synthetic.level
	if level.removed || level.asDerived() {
		return r
	}
	level.value = rows.define(projectedLevelAlias, level.projected())
	level.survives, level.levelSource, level.nonEmpty = nil, nil, false
	return r
}

// withDetectedLevelAndColumns is the column-aware companion of
// [pipelineRow.withSeriesLabels]: it augments the identity map with the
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
//	    <identity>,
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
// doesn't gain a spurious `{SeverityText:""}` key. A stage that removes or
// rewrites a column's label changes its entry ([pipelineRow.columnValue]).
//
// When `outerByLabels` is empty the function is
// [pipelineRow.withSeriesLabels] — bare `rate({}[5m])` and other
// no-outer-grouping queries keep their lean identity map. When nothing is
// left to synthesize, the identity is returned untouched so the plan carries
// no vestigial `mapConcat(base, map())`.
func (r pipelineRow) withDetectedLevelAndColumns(identity chplan.Expr, outerByLabels []string) chplan.Expr {
	// Samples grouped where they are extracted see a label a stage deleted as
	// empty, whatever a later stage wrote ([groupedLabel]).
	identity = r.withoutRewritten(identity)
	args := r.entries(func(l syntheticLabel) chplan.Expr { return r.groupedValue(l.name, r.seriesValue(l)) })
	grouping := r.groupingEntries(outerByLabels, r.groupedValue)
	return r.withSynthesized(identity, append(args, grouping...), r.synthesizesEmpty() || len(grouping) > 0, false)
}

// groupingEntries is the labels outerByLabels names, but for the matched
// labels, as entries of an identity map: value is given each label's name and
// what the pipeline left of it.
func (r pipelineRow) groupingEntries(outerByLabels []string, value func(string, chplan.Expr) chplan.Expr) []chplan.Expr {
	s := r.s
	var args []chplan.Expr
	for _, col := range topLevelColumnsReferencedBy(outerByLabels, s) {
		if r.stream.has(col) {
			// Among the matched labels already.
			continue
		}
		args = append(args, &chplan.LitString{V: col}, value(col, r.columnValue(col, columnString(col))))
	}
	// Non-top-level outer-by keys (e.g. an OTel structured-metadata
	// attribute like `query_kind`) are inflated into the synthesized
	// identity map so the post-RangeWindow outer aggregation
	// ([levelAwareGroupKey]) can read them back from the
	// ResourceAttributes-aliased identity column. Each value resolves
	// with the parsed > structured-metadata > stream precedence
	// [pipelineRow.labelValue] applies — without this inflation a
	// `sum by (query_kind) (count_over_time({...}[5m]))` collapses every
	// row into one `{query_kind:""}` series because `query_kind` lives in
	// LogAttributes, not in the bare ResourceAttributes identity base
	// (task #59). The enclosing `mapFilter((k, v) -> v != '')` drops the
	// key on rows where neither map carries it, so a stream-only or
	// absent key keeps its prior (empty-dropped) shape.
	//
	// The pipeline's labels map answers a key a parser stage extracted
	// (`sum by (category) (count_over_time({...} | json [5m]))`), which
	// neither raw column carries. It is a column of the row stage
	// ([rowLayers]), so the lookup nests no lambda in another's source map,
	// which ClickHouse rejects (`Recursive lambda ... (UNSUPPORTED_METHOD)`).
	for _, key := range structuredOuterByKeys(outerByLabels, s) {
		if r.stream.has(key) {
			// Among the matched labels already.
			continue
		}
		args = append(args, &chplan.LitString{V: key}, value(key, r.labelValue(key)))
	}
	return args
}

// withSynthesized adds entries, the arguments of a `map(…)`, to labels,
// leaving out the empty-valued ones when mayBeEmpty says there can be some.
//
// An entry replaces the label where labels already holds it: a level a stage
// wrote, and, where holdsMatched, a matched label. A series identity holds no
// matched label ([streamLabels.withoutMatched]), so the entries are appended
// to it, which takes ClickHouse less work per row.
func (r pipelineRow) withSynthesized(labels chplan.Expr, entries []chplan.Expr, mayBeEmpty, holdsMatched bool) chplan.Expr {
	if len(entries) == 0 {
		return labels
	}
	overlay := chplan.Expr(fnCall(chplan.FnMap, entries...))
	replaces := holdsMatched || r.synthetic.level.inLabels
	if mayBeEmpty || len(r.synthetic.matched) == 0 && !replaces {
		overlay = nonEmptyEntries(overlay)
	}
	if !replaces {
		return fnCall(chplan.FnMapMerge, labels, overlay)
	}
	return fnCall(chplan.FnMapUpdate, labels, overlay)
}

// columnValue is the value of the top-level OTel-CH column col as a label at
// the end of the pipeline: stored, the column itself, when no stage touched
// the label, and otherwise what the stages left ([syntheticLabel.lookup]).
func (r pipelineRow) columnValue(col string, stored chplan.Expr) chplan.Expr {
	for _, l := range r.synthetic.columns {
		if l.name == col && !l.asDerived() {
			return l.lookup(r.labels)
		}
	}
	return stored
}

// topLevelColumnLabel is the top-level OTel-CH column col as a label a
// pipeline's stages can remove or rewrite. ResourceAttributes can hold the
// label on a row whose column is unset.
func topLevelColumnLabel(col string) syntheticLabel {
	return syntheticLabel{name: col, value: columnString(col), inLabels: true}
}

// columnString is the top-level OTel-CH column col as a label value.
func columnString(col string) chplan.Expr {
	return fnCall(chplan.FnToString, topLevelColumnRef(col))
}

// nonEmptyEntries returns m without its empty-valued entries, a mapFilter
// on the value.
func nonEmptyEntries(m chplan.Expr) chplan.Expr {
	return mapFilterExpr(m, &chplan.Binary{
		Op:    chplan.OpNe,
		Left:  &chplan.BareIdent{Name: projectionValueParam},
		Right: &chplan.LitString{V: ""},
	})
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
	return fnCall(chplan.FnToJSONString, nonEmptyEntries(metadata))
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
