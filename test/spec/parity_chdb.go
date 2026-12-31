//go:build chdb

package spec

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/promql/promparse"
	"github.com/tsouza/cerberus/internal/testsql"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// parityQuery is one evaluation to run against a reference engine,
// independent of which engine answers it.
type parityQuery struct {
	// Expr is the query text, verbatim from the fixture.
	Expr string

	// Start is the instant for an instant query, or the range start.
	Start time.Time

	// End equals Start for an instant query.
	End time.Time

	// Step is zero for an instant query, and the range step otherwise.
	Step time.Duration
}

// referenceSample is one output sample, in the single shape both oracles
// are flattened into so one comparator can serve every head.
type referenceSample struct {
	Labels  map[string]string
	TMillis int64
	Value   float64

	// Histogram is the sample's native-histogram value, or nil when the
	// sample is an ordinary float. The two are never both meaningful:
	// see [oracle.Point] for why the distinction survives all the way to
	// the assertion instead of collapsing into Value.
	Histogram *oracle.Histogram
}

// seededSeries is the Prometheus-shaped input the reference engine
// evaluates. Its series carry the normalized metric name, the spelling
// cerberus answers every series under.
type seededSeries struct {
	series []oracle.Series
}

// storedNameIndex records the stored metric spelling behind each
// Prometheus input series, so that two stored spellings normalizing to the
// same label set are reported instead of silently merged into one
// reference series.
type storedNameIndex struct {
	bySeries map[string]string
}

func newStoredNameIndex() storedNameIndex {
	return storedNameIndex{bySeries: map[string]string{}}
}

// lokiParityEvaluator is the seam onto the AGPL-licensed Loki oracle.
//
// It is nil unless the `chdb_agpl_oracle` build tag is set, which is what
// compiles parity_loki_chdb.go and its init(). The indirection is not
// decoration: `github.com/grafana/loki/v3/pkg/logql` is AGPLv3 and this
// file is in the plain `chdb` build configuration, so a direct import
// here would drag AGPL code into every chdb-tagged lane. Every
// `//go:build` line in this tree is a single term (see
// test/regression/lint_build_tags_test.go), so `chdb && agpl_oracle`
// cannot be spelled directly and `chdb_agpl_oracle` — the synthetic tag
// CI already sets alongside both — carries the composition.
//
// A nil evaluator with a Loki-enrolled fixture is a hard failure, never a
// skip: it means the fixture's oracle was compiled out of the lane that
// was supposed to run it, which is exactly the silent non-check this
// whole mechanism exists to prevent.
var lokiParityEvaluator func(
	t *testing.T, db *sql.DB, c *Case, q parityQuery,
) (lokiReference, error)

var (
	errParityDisagreement = errors.New("parity disagreement")
	errParityRefusal      = errors.New("parity comparison refused")
	// errLogAnswersDisagree marks a disagreement between two log answers.
	errLogAnswersDisagree = errors.New("log answers disagree")
)

func parityDisagreement(err error) error { return fmt.Errorf("%w: %w", errParityDisagreement, err) }

// refusalClass names the structural obstacle a comparator refusal reports.
// Every refusal site names one, so exemptionVerdict can check the obstacle
// that actually stopped the comparison against the obstacle the fixture's
// `parity_exempt:` reason claims — a refusal of some OTHER kind is not
// evidence that the declared reason still holds.
type refusalClass string

const (
	// refusalNoRoundTrip: the fixture carries no `seed:` + `expected_rows:`,
	// so there is no answer to compare (ReasonEmittedSQLOnly, and the
	// rejection-only fixtures whose executable assertion lives elsewhere).
	refusalNoRoundTrip refusalClass = "no-round-trip"
	// refusalNonSampleProjection: the driver projection has no
	// Attributes/Value pair — a label-name list, a label-value list, an
	// exemplar array — so the Sample comparator has nothing to read.
	refusalNonSampleProjection refusalClass = "non-sample-projection"
	// refusalConflictingDuplicateTimestamp: the seed carries two different
	// samples at one (series, timestamp).
	refusalConflictingDuplicateTimestamp refusalClass = "conflicting-duplicate-timestamp"
	// refusalEmptySeedForSelector: the query reads a selector the seed
	// provisions zero rows for.
	refusalEmptySeedForSelector refusalClass = "empty-seed-for-selector"
	// refusalOrderSensitiveReference: the reference answer changed when the
	// same series were appended in reverse order.
	refusalOrderSensitiveReference refusalClass = "order-sensitive-reference-answer"
	// refusalReferenceEvaluation: the reference engine compiled the query
	// and then failed evaluating it over the data the oracle prepared —
	// Loki's own Exec error on a well-formed query, or Tempo's type error
	// on an attribute the in-process oracle handed it as a plain string.
	refusalReferenceEvaluation refusalClass = "reference-evaluation-error"
	// refusalSynthesizedDetectedLevel: two log answers compared in full
	// differ only by the `detected_level` label cerberus synthesises, which
	// the reference engine cannot carry (ScopeExceptDetectedLevel).
	refusalSynthesizedDetectedLevel refusalClass = "synthesized-detected-level"
	// refusalLogQueryReadsLevel: the log answers disagree, and the query
	// reads `detected_level`, whose value the reference engine never has.
	refusalLogQueryReadsLevel refusalClass = "log-query-reads-detected-level"
	// refusalEmptyLogAnswer: neither engine answers a line to a log query
	// over a seed that holds some.
	refusalEmptyLogAnswer refusalClass = "empty-log-answer"
	// refusalSeedNotStreams: the logs seed lacks a column every Loki
	// stream needs (Timestamp, Body, ResourceAttributes).
	refusalSeedNotStreams refusalClass = "seed-not-loki-streams"
	// refusalOpaqueColumn: the logs seed populates a column upstream's
	// in-process querier never shows its engine (LogAttributes).
	refusalOpaqueColumn refusalClass = "opaque-column-seeded"
	// refusalNarrowingSection: the TraceQL fixture's `search_limit:` binds on
	// the reference answer, which upstream truncates in its fetch layer.
	refusalNarrowingSection refusalClass = "narrowing-section"
	// refusalEmptySpanSeed: the traces seed produced no readable span.
	refusalEmptySpanSeed refusalClass = "empty-span-seed"
	// refusalSeedWithoutSpanIdentity: the traces seed declares no TraceId
	// or no SpanId column, so no span it produces can be identified.
	refusalSeedWithoutSpanIdentity refusalClass = "seed-without-span-identity"
	// refusalDuplicateSpanIdentity: the same (TraceId, SpanId) appears on
	// more than one seeded row or more than one expected row.
	refusalDuplicateSpanIdentity refusalClass = "duplicate-span-identity"
	// refusalReferenceRejectedQuery: the reference engine rejected the
	// query TEXT before any data (Tempo's compile-time validation of an
	// intrinsic it does not implement, either upstream parser on a cerberus
	// extension it does not parse) — the engine's own verdict.
	refusalReferenceRejectedQuery refusalClass = "reference-rejected-query"
	// refusalUnrepresentableSpan: a seeded span carries more than one event
	// or link, which the in-process oracle's flat scope cannot represent
	// while the reference fetch layer matches per record.
	refusalUnrepresentableSpan refusalClass = "unrepresentable-span"
	// refusalNonSpanProjection: the TraceQL fixture's projection is not the
	// canonical span shape (an aggregate or metrics projection), so it
	// identifies no set of spans.
	refusalNonSpanProjection refusalClass = "non-span-projection"
)

// parityRefusalError is what every comparator refusal returns: the
// errParityRefusal sentinel (errors.Is still matches it), the class naming
// the obstacle, and the site's own message.
type parityRefusalError struct {
	class refusalClass
	err   error
}

func (e *parityRefusalError) Error() string {
	return fmt.Sprintf("%v [%s]: %v", errParityRefusal, e.class, e.err)
}

func (e *parityRefusalError) Unwrap() error { return e.err }

func (e *parityRefusalError) Is(target error) bool { return target == errParityRefusal }

func parityRefusal(class refusalClass, err error) error {
	return &parityRefusalError{class: class, err: err}
}

// refusalClassOf reports the class a refusal carries; ok is false for any
// error that is not a comparator refusal.
func refusalClassOf(err error) (class refusalClass, ok bool) {
	var refusal *parityRefusalError
	if errors.As(err, &refusal) {
		return refusal.class, true
	}
	return "", false
}

// exemptionEvidence is the liveness evidence that proves ONE declared
// exemption reason still holds: whether an actual comparison disagreement
// does, and which refusal classes do. A refusal outside the list, or a
// disagreement for a reason that promises a refusal, is a fixture citing
// the wrong reason — the obstacle it names is not the one that stopped the
// comparison — and fails the check rather than keeping the exemption live.
//
// logDisagreementIsADefect narrows disagreement to an answer of samples: two
// log answers that disagree then prove nothing but the refusals do, so a
// wrong log answer cannot be exempted under the reason.
type exemptionEvidence struct {
	disagreement             bool
	logDisagreementIsADefect bool
	refusals                 []refusalClass
}

// exemptionEvidenceByReason pairs every reason in parityExemptReasons with
// the evidence that proves it; TestParityExemptReasonsAllHaveEvidence pins
// the two vocabularies to each other. Each entry follows from the reason's
// own doc comment in parity_exempt.go:
//
//   - a reason about the SEED (vacuous-empty-input, duplicate-timestamp-seed,
//     duplicate-span-seed, structured-metadata-unobservable's seeded face)
//     is proven by the refusal that reads that seed fact back;
//   - a reason about the COMPARATOR's reach (no-comparable-oracle,
//     emitted-sql-only, rejection-only) by the refusal naming the shape it
//     cannot read;
//   - a reason about the REFERENCE ENGINE (reference-intrinsic-unsupported,
//     reference-rejected-query, reference-pipeline-error) by the engine's
//     own rejection or failed evaluation; oracle-untyped-attributes, whose obstacle is a value the
//     in-process oracle prepared wrongly, by the type error that value
//     provokes in the engine as well as by a disagreement;
//   - a reason whose obstacle is that the two engines answer DIFFERENTLY
//     (reference-fetch-layer, reference-sharded-path-only,
//     trace-longer-than-lookback, oracle-untyped-attributes,
//     nondeterministic-selection,
//     structured-metadata-unobservable's detected_level face in a metric
//     answer) by an actual disagreement, plus the refusals that same
//     mechanism produces first. A log answer that disagrees proves
//     structured-metadata-unobservable only when the query reads the level.
//
// refusalSynthesizedDetectedLevel proves no reason: a fixture whose only
// difference is that label enrols with `scope: except-detected-level`, and
// exemptionVerdict reports it as a stale exemption whatever the reason.
var exemptionEvidenceByReason = map[string]exemptionEvidence{
	ReasonNondeterministicSelection: {
		disagreement: true, refusals: []refusalClass{refusalOrderSensitiveReference},
	},
	ReasonNoComparableOracle: {
		refusals: []refusalClass{refusalNonSampleProjection, refusalNonSpanProjection},
	},
	ReasonRejectionOnly:     {refusals: []refusalClass{refusalNoRoundTrip}},
	ReasonVacuousEmptyInput: {refusals: []refusalClass{refusalEmptySeedForSelector, refusalEmptyLogAnswer}},
	ReasonDuplicateTimestampSeed: {
		refusals: []refusalClass{refusalConflictingDuplicateTimestamp},
	},
	ReasonStructuredMetadataUnobservable: {
		disagreement: true, logDisagreementIsADefect: true,
		refusals: []refusalClass{refusalOpaqueColumn, refusalLogQueryReadsLevel},
	},
	ReasonReferenceShardedPathOnly: {disagreement: true},
	ReasonReferenceFetchLayer: {
		disagreement: true,
		refusals:     []refusalClass{refusalNarrowingSection, refusalUnrepresentableSpan},
	},
	ReasonTraceLongerThanLookback: {disagreement: true},
	ReasonEmittedSQLOnly:          {refusals: []refusalClass{refusalNoRoundTrip}},
	ReasonDuplicateSpanSeed:       {refusals: []refusalClass{refusalDuplicateSpanIdentity}},
	ReasonOracleUntypedAttributes: {
		disagreement: true, refusals: []refusalClass{refusalReferenceEvaluation},
	},
	ReasonReferenceIntrinsicUnsupported: {
		refusals: []refusalClass{refusalReferenceRejectedQuery},
	},
	ReasonReferenceRejectedQuery: {refusals: []refusalClass{refusalReferenceRejectedQuery}},
	ReasonReferencePipelineError: {refusals: []refusalClass{refusalReferenceEvaluation}},
}

// RunParity checks a fixture's answer against a REAL reference engine.
//
// It is the half of the parity layer that must live in package spec,
// because it touches the chDB session and therefore chdbEngineMu. The
// evaluation itself lives in test/spec/parityoracle/{promql,logql}, which
// import nothing from cerberus — see those packages' doc comments, and
// the disjointness gate in test/regression that enforces it.
//
// # There is no update path here, on purpose
//
// [RunRoundTrip] rewrites `expected_rows` under GOLDEN_UPDATE=1. This
// function has no such branch and never will: the value it compares
// against is computed by the reference engine on every run, so there is no
// artefact for regeneration to overwrite. That is the whole design.
// GOLDEN_UPDATE=1 changes nothing about this check, which is what makes a
// semantic regression impossible to absorb rather than merely likely to be
// noticed.
//
// A fixture with `parity_exempt:` instead is run against the synthesized
// full contract its query language would normally carry. Agreement is a
// failure because it proves the exemption has gone stale. A fixture carrying
// neither declaration is a no-op here; the corpus-wide coverage gate rejects
// that state separately.
//
// # Dispatch
//
// Which reference engine answers is the fixture's own declaration, so the
// runner selects on it rather than on which head's test called. An oracle
// with no runner compiled into this lane is a FATAL error, never a silent
// pass: a fixture that believes it is enrolled and is not would be the
// hollow green the whole mechanism exists to prevent.
func RunParity(t *testing.T, c *Case, eval ParityEval, roundTrip RoundTripResult) {
	t.Helper()

	p, enrolled, err := LoadParity(c)
	if err != nil {
		t.Fatalf("LoadParity: %v", err)
	}
	exemption, exempted, err := LoadParityExempt(c)
	if err != nil {
		t.Fatalf("LoadParityExempt: %v", err)
	}
	if enrolled && exempted {
		t.Fatalf("fixture %s carries both `parity:` and `parity_exempt:`", c.Name)
	}
	if !enrolled && !exempted {
		return
	}
	if exempted {
		p, err = synthesizedParity(c, eval)
		if err != nil {
			t.Fatalf("fixture %s: synthesize parity contract: %v", c.Name, err)
		}
	}

	err = runParity(t, c, p, eval, roundTrip)
	if enrolled {
		if err != nil {
			t.Fatalf("fixture %s: %v", c.Name, err)
		}
		return
	}
	if err := exemptionVerdict(c, exemption, p, err); err != nil {
		t.Fatal(err)
	}
}

// exemptionVerdict accepts, as evidence that an exemption remains live,
// only the disagreement or comparator refusal that proves the DECLARED
// reason (exemptionEvidenceByReason). Agreement means the exemption has
// gone stale. A disagreement or refusal of another kind means the fixture
// cites the wrong reason: some obstacle exists, but not the one it names,
// so a change that removed the named obstacle would go unnoticed. Harness,
// fixture-handoff, and build-configuration failures are returned as such:
// treating those as liveness would let a broken checker preserve every
// stale exemption indefinitely.
func exemptionVerdict(c *Case, exemption *ParityExempt, p *Parity, comparisonErr error) error {
	if comparisonErr == nil {
		return fmt.Errorf(
			"fixture %s has a stale `parity_exempt:` declaration (%s: %s): its synthesized "+
				"%s %s comparison now agrees with the reference engine; replace the exemption "+
				"with `parity:` enrollment",
			c.Name, exemption.Reason, exemption.Detail, p.Oracle, p.Endpoint,
		)
	}
	if class, ok := refusalClassOf(comparisonErr); ok && class == refusalSynthesizedDetectedLevel {
		return fmt.Errorf(
			"fixture %s has a stale `parity_exempt:` declaration (%s: %s): its log answer now "+
				"agrees with the reference engine but for the synthesised `detected_level` label; "+
				"replace the exemption with `parity:` enrollment under `scope: %s`: %w",
			c.Name, exemption.Reason, exemption.Detail, ScopeExceptDetectedLevel, comparisonErr,
		)
	}
	evidence, known := exemptionEvidenceByReason[exemption.Reason]
	if !known {
		return fmt.Errorf(
			"fixture %s: exemption reason %q has no liveness evidence declared in exemptionEvidenceByReason",
			c.Name, exemption.Reason,
		)
	}
	if class, ok := refusalClassOf(comparisonErr); ok {
		if slices.Contains(evidence.refusals, class) {
			return nil
		}
		return fmt.Errorf(
			"fixture %s: `parity_exempt:` cites the wrong reason: %s is proven by %v%s, but the "+
				"comparator refused for %q — the obstacle this exemption names is not what stops "+
				"the comparison; declare the reason that does, or remove the obstacle: %w",
			c.Name, exemption.Reason, evidence.refusals,
			map[bool]string{true: " or an actual disagreement", false: ""}[evidence.disagreement],
			class, comparisonErr,
		)
	}
	if errors.Is(comparisonErr, errParityDisagreement) {
		isLog := errors.Is(comparisonErr, errLogAnswersDisagree)
		if evidence.disagreement && (!isLog || !evidence.logDisagreementIsADefect) {
			return nil
		}
		return fmt.Errorf(
			"fixture %s: `parity_exempt:` cites the wrong reason: %s promises a comparator refusal "+
				"(%v), but the comparison RAN and disagreed — the obstacle this exemption names is not "+
				"what stops the comparison; declare the reason that does, or fix the divergence: %w",
			c.Name, exemption.Reason, evidence.refusals, comparisonErr,
		)
	}
	return fmt.Errorf("fixture %s: exemption liveness check could not run: %w", c.Name, comparisonErr)
}

// synthesizedParity derives the full comparison contract an exempt fixture
// would carry if its claimed obstacle disappeared. The query section, rather
// than the exemption reason, is authoritative so no reason-specific predicate
// can turn this liveness check into an allow-list.
func synthesizedParity(c *Case, eval ParityEval) (*Parity, error) {
	type candidate struct {
		section string
		oracle  string
	}
	candidates := []candidate{
		{section: "query.promql", oracle: OraclePrometheus},
		{section: "query.logql", oracle: OracleLoki},
		{section: "query.traceql", oracle: OracleTempo},
	}
	var found []candidate
	for _, candidate := range candidates {
		if _, ok := c.Section(candidate.section); ok {
			found = append(found, candidate)
		}
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("found %d query-language sections, want exactly one", len(found))
	}

	endpoint := EndpointInstant
	if found[0].oracle == OracleTempo {
		endpoint = EndpointSearch
	} else if eval.IsRange() {
		endpoint = EndpointRange
	}
	return &Parity{Oracle: found[0].oracle, Endpoint: endpoint, Scope: ScopeFull}, nil
}

// runParity performs one declared comparison and returns every refusal or
// disagreement as data. RunParity is the reporting wrapper: enrolled fixtures
// require nil, while exempt fixtures require a non-nil result.
func runParity(t *testing.T, c *Case, p *Parity, eval ParityEval, roundTrip RoundTripResult) error {
	t.Helper()

	rt, err := LoadRoundTrip(c)
	if err != nil {
		return fmt.Errorf("LoadRoundTrip: %w", err)
	}
	if !rt.IsRoundTrip() {
		return parityRefusal(refusalNoRoundTrip, fmt.Errorf(
			"fixture %s carries a `parity:` section but no executable round-trip. "+
				"The parity check reads the seeded rows back out of chDB, so it needs the same "+
				"`seed:` + `expected_rows:` opt-in RunRoundTrip needs", c.Name,
		))
	}
	if !roundTrip.seeded || roundTrip.fixtureName != c.Name {
		return fmt.Errorf(
			"fixture %s: parity requires the successful RunRoundTripSQL result for the same fixture; "+
				"got fixture %q (seeded=%t)",
			c.Name, roundTrip.fixtureName, roundTrip.seeded,
		)
	}

	if p.Scope == ScopeExceptDetectedLevel && p.Oracle != OracleLoki {
		return fmt.Errorf(
			"fixture %s declares `scope: %s`, which applies to a LogQL log query only, but its "+
				"oracle is %q", c.Name, ScopeExceptDetectedLevel, p.Oracle,
		)
	}

	// Tempo's spanset pipeline has no evaluation instant and compares the
	// set of matched SPANS, not a sample stream, so it does not fit the
	// sample-shaped dispatch below. runTempoParity owns its own chDB
	// session, query section (`query.traceql`), and comparison entirely.
	if p.Oracle == OracleTempo {
		return runTempoParity(t, c, p, rt)
	}

	querySection := parityQuerySections[p.Oracle]
	if querySection == "" {
		return fmt.Errorf("oracle %q has no runner in this lane", p.Oracle)
	}
	query, ok := c.Section(querySection)
	if !ok {
		return fmt.Errorf("oracle %q requires a %s section", p.Oracle, querySection)
	}

	// Serialize the whole engine span, same contract RunRoundTrip honours.
	chdbEngineMu.Lock()
	defer chdbEngineMu.Unlock()

	db := OpenChDB(t)

	q := parityQuery{
		Expr:  resolveAtModifiers(strings.TrimSpace(query), eval.Start, eval.End, eval.Step),
		Start: eval.Start,
		End:   eval.End,
		Step:  eval.Step,
	}

	var got []referenceSample
	switch p.Oracle {
	case OraclePrometheus:
		got, err = evaluatePrometheusParity(t, db, c, rt, q)
	case OracleLoki:
		if lokiParityEvaluator == nil {
			return fmt.Errorf(
				"fixture %s is enrolled against the %q oracle, but this lane was built without "+
					"the `chdb_agpl_oracle` build tag, so the Loki oracle is compiled out and the "+
					"fixture would be checked against nothing. Run this package with "+
					"`-tags chdb,agpl_oracle,chdb_agpl_oracle`", c.Name, p.Oracle,
			)
		}
		var ref lokiReference
		if ref, err = lokiParityEvaluator(t, db, c, q); err == nil && ref.logQuery {
			err = compareLogStreams(c, p, roundTrip.projectionColumns, roundTrip.cells, ref.streams)
			if ref.readsLevel && errors.Is(err, errParityDisagreement) {
				return parityRefusal(refusalLogQueryReadsLevel, err)
			}
			return err
		}
		got = ref.samples
		if err == nil && p.Scope == ScopeExceptDetectedLevel {
			return fmt.Errorf(
				"fixture %s declares `scope: %s`, which applies to a LogQL log query only, but its "+
					"query is a metric query", c.Name, ScopeExceptDetectedLevel,
			)
		}
	default:
		return fmt.Errorf("oracle %q has no runner in this lane", p.Oracle)
	}
	if err != nil {
		return err
	}

	cols := roundTrip.projectionColumns
	if len(cols) == 0 {
		return errors.New("RunRoundTripSQL returned no driver projection columns")
	}
	sc, err := locateSampleColumns(cols)
	if err != nil {
		// locateSampleColumns fails only on a structural fact about the
		// projection itself — no Attributes and/or no Value column — which
		// is fixed by the query shape and cannot change from one run to the
		// next. A metadata-catalog fixture's single `value` column is never
		// going to grow a Sample's Attributes/Value pair, so this is a
		// permanent refusal to compare at the row layer, the same category
		// [exemptionVerdict] already accepts from an actual disagreement,
		// not an unclassified harness error.
		return parityRefusal(refusalNonSampleProjection, err)
	}

	// A projection with no TimeUnix column cannot answer a comparison that
	// includes timestamps. Failing here rather than defaulting the missing
	// side to zero is the difference between reporting that the check
	// cannot be made and silently making a different, weaker one.
	compareTimestamps := comparesTimestamps(p.Oracle, eval.Step)
	if compareTimestamps && sc.ts < 0 {
		// A LogQL INSTANT answer has no per-row timestamp on the wire, so
		// a projection that carries no timestamp column is not hiding one
		// — it has none to hide. internal/api/loki's toVector stamps
		// EVERY vector sample at the request's evaluation instant and
		// uses a row's own timestamp only to pick the latest per series,
		// so the number a row carries never reaches the response. The
		// windowless range-aggregation path (`count_over_time(...)` with
		// no `sum by`) projects only (ResourceAttributes, Value) for that
		// reason.
		//
		// This is deliberately not a general escape from the timestamp
		// comparison. A RANGE query stamps at step anchors that DO reach
		// the wire, so it still fails here; and an instant projection
		// that does carry TimeUnix still has it compared, which is what
		// keeps the 25 already-enrolled instant fixtures checking the
		// anchor their lowering chose.
		if p.Oracle == OracleLoki && eval.Step == 0 {
			compareTimestamps = false
		} else {
			return fmt.Errorf(
				"fixture %s: its answer's timestamps participate in the comparison, but the "+
					"projection (%s) carries no %s column to compare them against",
				c.Name, strings.Join(cols, ", "), colTimeUnix,
			)
		}
	}

	return compareAgainstReference(t, c, p, rt, sc, got, compareTimestamps, q.Expr)
}

// atStartModifier / atEndModifier are the two `@` modifiers whose
// resolved instant depends on the query's own window rather than on a
// literal in the expression.
const (
	atStartModifier = "@ start()"
	atEndModifier   = "@ end()"
)

// resolveAtModifiers rewrites `@ start()` / `@ end()` into the instants
// they resolve to over [start, end].
//
// # Why the reference engine cannot just be handed the query
//
// A fixture exercising `start()` and `end()` has to be lowered over a
// window whose two ends DIFFER, or the two modifiers resolve to the same
// instant and the fixture tests nothing. The lowering harness does that
// with a fixed [start, end] pair, and cerberus answers with a single
// sample taken at the resolved anchor.
//
// Prometheus has no query shape with that combination. An instant query
// has start == end, so both modifiers collapse; a range query over
// [start, end] resolves them correctly but answers with a sample at every
// step, which is not the single sample cerberus was asked for. Handing
// the reference either one compares two different questions.
//
// Substituting the resolved literal is the definition of the modifier at
// that window, not a reimplementation of cerberus's lowering: `start()`
// over a query starting at 100 IS `@ 100`, per the PromQL specification.
// The reference then evaluates the substituted query as an instant query
// at End, and everything about the expression other than the anchor is
// still evaluated independently. A cerberus lowering that resolved the
// anchor to the WRONG instant reads a different sample than the reference
// does and fails here, which is precisely the bug class the modifier has.
//
// A range query needs no substitution: its window reaches the reference
// engine intact, so Prometheus resolves both modifiers itself.
func resolveAtModifiers(expr string, start, end time.Time, step time.Duration) string {
	if step > 0 || start.Equal(end) {
		return expr
	}
	expr = strings.ReplaceAll(expr, atStartModifier, atInstant(start))
	return strings.ReplaceAll(expr, atEndModifier, atInstant(end))
}

func atInstant(t time.Time) string {
	return "@ " + strconv.FormatInt(t.Unix(), 10)
}

// parityQuerySections maps an oracle to the TXTAR section holding the
// query it answers. A missing entry is what makes an oracle with no
// runner in this lane fail loudly rather than evaluate nothing.
var parityQuerySections = map[string]string{
	OraclePrometheus: "query.promql",
	OracleLoki:       "query.logql",
}

// comparesTimestamps decides whether the output timestamps participate in
// the comparison, and the answer differs by head because the two heads
// stamp an INSTANT result differently.
//
// Prometheus stamps an instant result at the EVALUATION INSTANT, while
// cerberus's PromQL row carries the source sample time (`max(TimeUnix) AS
// lwr_ts`) and the HTTP layer is what re-presents it at eval time.
// Comparing those two numbers would compare two different quantities and
// fail every sparse fixture for a reason unrelated to the query. Nothing
// is lost from the bug classes this exists to catch: `timestamp()`
// reports the sample's time as a VALUE.
//
// The LogQL instant lowering has no such asymmetry — cerberus projects
// `now64(?) AS TimeUnix`, the eval instant itself, which is exactly what
// Loki stamps — so its timestamps ARE compared, and a fixture that
// anchored its answer to the wrong instant fails here.
//
// A RANGE query on either head stamps at step anchors on both sides, so
// timestamps are always compared there.
func comparesTimestamps(oracleName string, step time.Duration) bool {
	return step > 0 || oracleName == OracleLoki
}

// exprReadsSeries reports whether a parsed PromQL expression can read ANY
// vector or matrix selector — i.e. whether an empty seeded series set is a
// meaningful signal that the seed is missing data the query needs, or the
// query's own CORRECT, data-independent answer (a pure scalar/time
// function like `pi()`, `time()`, `vector(5)`, `year()`). A parse error is
// reported as err rather than silently treated as "no selector" — the
// caller keeps its normal failure path in that case, exactly as it did
// before this function existed.
func exprReadsSeries(expr string) (bool, error) {
	// promparse.New is the parser the real lowering pipeline uses, so a
	// fixture exercising an experimental PromQL function parses the same
	// way here as it does in production.
	p := promparse.New()
	e, err := p.ParseExpr(expr)
	if err != nil {
		return false, err
	}
	reads := false
	parser.Inspect(e, func(node parser.Node, _ []parser.Node) error {
		switch node.(type) {
		case *parser.VectorSelector, *parser.MatrixSelector:
			reads = true
		}
		return nil
	})
	return reads, nil
}

// evaluatePrometheusParity answers q with the real upstream Prometheus
// engine over the rows the seed actually landed in chDB.
func evaluatePrometheusParity(
	t *testing.T, db *sql.DB, c *Case, rt *RoundTripSections, q parityQuery,
) ([]referenceSample, error) {
	t.Helper()

	seeded, err := readSeededSeries(db, rt, resourceLabelAllowlist(c), q.Expr)
	if err != nil {
		return nil, fmt.Errorf("read seeded series back: %w", err)
	}
	if hasConflictingDuplicateTimestamp(seeded.series) {
		return nil, parityRefusal(refusalConflictingDuplicateTimestamp, errors.New(
			"seed contains different samples for one series timestamp, so neither engine has a stable survivor to compare",
		))
	}
	if len(seeded.series) == 0 {
		// A genuinely empty series set is only a vacuous check — and
		// therefore a REFUSAL — when the query reads one. `pi()`, `time()`,
		// `vector(5)`, `year()` and friends are pure scalar/time functions
		// that read no selector at all, so zero series is their CORRECT,
		// intended seeded state (see e.g. pi_constant.txtar, whose `seed:`
		// deliberately creates otel_metrics_gauge with no INSERT). Before
		// #1987's per-fixture session isolation, this branch was reachable
		// only by accident: a selector-free fixture's `readSeededSeries`
		// call actually saw a PRIOR fixture's leftover rows in the shared
		// chDB session, so len(series) was spuriously nonzero and this
		// guard never fired — it was never exercised against its own
		// intended case until sessions became genuinely isolated.
		//
		// A query that DOES read a selector and seeds zero series for it
		// (e.g. absent(sum(up)) with an empty `up` table) is not a broken
		// fixture either: the seed is deliberately empty, on purpose, and
		// no reference answer computed from zero input rows can ever be
		// distinguished from any other — the comparison is structurally
		// vacuous, permanently, no matter what cerberus answers. That is
		// [parityRefusal], the same category [exemptionVerdict] already
		// accepts from an actual disagreement, rather than an unclassified
		// error: a name-based exception would be an allow-list, but "the
		// seed produced zero rows for a selector the query reads" is a
		// structural fact about the data, checked the same way for every
		// fixture. A parse failure inspecting the expression, by contrast,
		// stays unclassified — a broken inspector must not be able to
		// manufacture liveness evidence for a stale exemption.
		needsSeries, serr := exprReadsSeries(q.Expr)
		if serr != nil {
			return nil, fmt.Errorf(
				"fixture %s: inspect whether the reference query reads a selector: %w", c.Name, serr,
			)
		}
		if needsSeries {
			return nil, parityRefusal(refusalEmptySeedForSelector, fmt.Errorf(
				"fixture %s: seed produced no readable series, so the reference engine would "+
					"trivially agree with any answer", c.Name,
			))
		}
	}

	got, err := oracle.Evaluate(t, seeded.series, oracle.Query{
		Expr:  q.Expr,
		Start: q.Start,
		End:   q.End,
		Step:  q.Step,
	})
	if err != nil {
		return nil, err
	}
	orderSensitive, err := hasOrderSensitiveSelection(q.Expr)
	if err != nil {
		return nil, fmt.Errorf("inspect reference query ordering sensitivity: %w", err)
	}
	if orderSensitive && len(seeded.series) > 1 {
		permuted, err := reverseSeriesSchedule(seeded.series)
		if err != nil {
			return nil, err
		}
		alternate, err := oracle.Evaluate(t, permuted, oracle.Query{
			Expr: q.Expr, Start: q.Start, End: q.End, Step: q.Step,
		})
		if err != nil {
			return nil, fmt.Errorf("evaluate permuted reference input: %w", err)
		}
		if !reflect.DeepEqual(got, alternate) {
			return nil, parityRefusal(refusalOrderSensitiveReference, errors.New(
				"reference answer changes when the same input series arrive in reverse order, so there is no stable answer to compare",
			))
		}
	}

	out := make([]referenceSample, 0, len(got))
	for _, r := range got {
		out = append(out, referenceSample{
			Labels:    r.Labels,
			TMillis:   r.TMillis,
			Value:     r.Value,
			Histogram: r.Histogram,
		})
	}
	return out, nil
}

func hasOrderSensitiveSelection(expr string) (bool, error) {
	p := promparse.New()
	e, err := p.ParseExpr(expr)
	if err != nil {
		return false, err
	}
	found := false
	parser.Inspect(e, func(node parser.Node, _ []parser.Node) error {
		if aggregate, ok := node.(*parser.AggregateExpr); ok && aggregate.Op == parser.LIMITK {
			found = true
		}
		return nil
	})
	return found, nil
}

func reverseSeriesSchedule(series []oracle.Series) ([]oracle.Series, error) {
	permuted := slices.Clone(series)
	slices.Reverse(permuted)
	if len(series) > 1 && labelKey(series[0].Labels) == labelKey(permuted[0].Labels) {
		return nil, errors.New("failed to perturb reference series append schedule")
	}
	return permuted, nil
}

func hasConflictingDuplicateTimestamp(series []oracle.Series) bool {
	for _, s := range series {
		for i := 1; i < len(s.Points); i++ {
			previous, current := s.Points[i-1], s.Points[i]
			if previous.TMillis == current.TMillis &&
				(previous.Value != current.Value || !reflect.DeepEqual(previous.Histogram, current.Histogram)) {
				return true
			}
		}
	}
	return false
}

// seededMetricsTables are the metric tables a PromQL fixture's seed may
// create. The reader unions whichever ones exist, because a fixture seeds
// only the tables its own query needs.
var seededMetricsTables = []string{
	"otel_metrics_gauge",
	"otel_metrics_sum",
}

// readSeededSeries reads the seeded rows back OUT of chDB and groups them
// into reference-engine series.
//
// Reading back rather than re-parsing the `seed:` text is deliberate: it
// shows the oracle the data as it ACTUALLY LANDED — after DEFAULTs, after
// coercion — instead of as the SQL claims it will land. Otherwise a
// disagreement about what the seed means would be invisible to exactly the
// check meant to find disagreements.
func readSeededSeries(
	db *sql.DB, rt *RoundTripSections, allow resourceAllowlist, expr string,
) (seededSeries, error) {
	byKey := map[string]*oracle.Series{}
	deltaSeries := map[string]bool{}
	storedNames := newStoredNameIndex()
	seedCols := testsql.SeedTableColumns(rt.Seed)

	for _, table := range seededMetricsTables {
		//nolint:gosec // every fragment is chosen from this file's own
		// constants, keyed off the seed's declared columns; no fixture
		// text reaches the query.
		q := "SELECT MetricName, toJSONString(Attributes), " +
			resourceAttributesProjection(seedCols[table]) + ", " +
			serviceNameProjection(seedCols[table]) + ", " +
			"toUnixTimestamp64Milli(TimeUnix), " + temporalityProjection(seedCols[table]) + ", Value, " +
			flagsProjection(seedCols[table]) + " " +
			"FROM " + table + " ORDER BY MetricName, TimeUnix"
		rows, ok, err := querySeededTable(db, table, q)
		if err != nil {
			return seededSeries{}, err
		}
		if !ok {
			continue
		}
		if err := scanSeriesRows(rows, byKey, &storedNames, allow, deltaSeries); err != nil {
			_ = rows.Close()
			return seededSeries{}, err
		}
		if err := rows.Close(); err != nil {
			return seededSeries{}, err
		}
	}

	if err := readSeededClassicHistograms(db, rt, allow, byKey, &storedNames, deltaSeries); err != nil {
		return seededSeries{}, err
	}
	infoSecondArgMatchers, err := infoSecondArgHistogramMatchers(expr)
	if err != nil {
		return seededSeries{}, err
	}
	if err := readSeededNativeHistograms(
		db, rt, allow, byKey, &storedNames, exactMetricNameSelectors(expr), infoSecondArgMatchers, deltaSeries,
	); err != nil {
		return seededSeries{}, err
	}
	if err := cumulativeDeltaSeries(byKey, deltaSeries); err != nil {
		return seededSeries{}, err
	}

	out := make([]oracle.Series, 0, len(byKey))
	for _, s := range byKey {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		return labelKey(out[i].Labels) < labelKey(out[j].Labels)
	})
	return seededSeries{series: out}, nil
}

func scanSeriesRows(
	rows *sql.Rows, byKey map[string]*oracle.Series, storedNames *storedNameIndex, allow resourceAllowlist,
	deltaSeries map[string]bool,
) error {
	for rows.Next() {
		var name, attrsJSON, resAttrsJSON, serviceName string
		var tsMillis, temporality int64
		var sampleValue float64
		var flags uint32
		if err := rows.Scan(
			&name, &attrsJSON, &resAttrsJSON, &serviceName, &tsMillis, &temporality, &sampleValue, &flags,
		); err != nil {
			return err
		}
		sampleValue = referenceSampleValue(sampleValue, flags)
		lbls, err := labelsFromSeededRow(name, attrsJSON, resAttrsJSON, serviceName, allow)
		if err != nil {
			return err
		}
		if err := storedNames.record(lbls, name); err != nil {
			return err
		}
		key := labelKey(lbls)
		markDeltaSeries(deltaSeries, key, temporality)
		s, ok := byKey[key]
		if !ok {
			s = &oracle.Series{Labels: lbls}
			byKey[key] = s
		}
		s.Points = append(s.Points, oracle.Point{TMillis: tsMillis, Value: sampleValue})
	}
	return rows.Err()
}

// otelNoRecordedValueFlag is the OTel data-point flag bit the collector's
// prometheusreceiver sets on a scraped Prometheus stale marker, storing the
// point with an empty value (Value = 0 in ClickHouse).
const otelNoRecordedValueFlag = 1

// referenceSampleValue is the sample the reference Prometheus holds for a
// seeded row: the row's Value, or for a row carrying the NoRecordedValue
// flag, the stale marker the collector translated it from.
func referenceSampleValue(v float64, flags uint32) float64 {
	if flags&otelNoRecordedValueFlag != 0 {
		return math.Float64frombits(value.StaleNaN)
	}
	return v
}

// cumulativeDeltaSeries adapts OTel DELTA observations to the cumulative
// series upstream Prometheus accepts. It is intentionally a test-input
// translation, not a call into Cerberus's lowering or temporality logic.
func cumulativeDeltaSeries(byKey map[string]*oracle.Series, deltaSeries map[string]bool) error {
	for key := range deltaSeries {
		series := byKey[key]
		if series == nil {
			return fmt.Errorf("DELTA series %s was not read", key)
		}
		sort.Slice(series.Points, func(i, j int) bool {
			return series.Points[i].TMillis < series.Points[j].TMillis
		})

		var cumulative *oracle.Histogram
		for i := range series.Points {
			point := &series.Points[i]
			if point.Histogram == nil {
				if cumulative != nil {
					return fmt.Errorf("DELTA series %s mixes float and histogram samples", key)
				}
				if i > 0 {
					point.Value += series.Points[i-1].Value
				}
				continue
			}
			if i > 0 && cumulative == nil {
				return fmt.Errorf("DELTA series %s mixes float and histogram samples", key)
			}
			var err error
			cumulative, err = addDeltaHistogram(cumulative, point.Histogram)
			if err != nil {
				return fmt.Errorf("DELTA series %s: %w", key, err)
			}
			point.Histogram = cumulative
		}
	}
	return nil
}

func addDeltaHistogram(total, delta *oracle.Histogram) (*oracle.Histogram, error) {
	if total == nil {
		return cloneHistogram(delta), nil
	}
	// An exponential histogram may reduce resolution between observations.
	// Downscaling both sides to the coarsest scale preserves every observation:
	// a source bucket maps to the containing target bucket by arithmetic index
	// division. This is stated here from the data model, not reused from the
	// system under test.
	targetScale := min(total.Scale, delta.Scale)
	total = downscaleHistogram(total, targetScale)
	delta = downscaleHistogram(delta, targetScale)
	positiveOffset, positive := addHistogramBuckets(
		total.PositiveOffset, total.PositiveBuckets, delta.PositiveOffset, delta.PositiveBuckets,
	)
	negativeOffset, negative := addHistogramBuckets(
		total.NegativeOffset, total.NegativeBuckets, delta.NegativeOffset, delta.NegativeBuckets,
	)
	return &oracle.Histogram{
		Count:           total.Count + delta.Count,
		Sum:             total.Sum + delta.Sum,
		Scale:           total.Scale,
		ZeroThreshold:   total.ZeroThreshold,
		ZeroCount:       total.ZeroCount + delta.ZeroCount,
		PositiveOffset:  positiveOffset,
		PositiveBuckets: positive,
		NegativeOffset:  negativeOffset,
		NegativeBuckets: negative,
	}, nil
}

func downscaleHistogram(h *oracle.Histogram, targetScale int32) *oracle.Histogram {
	if h.Scale == targetScale {
		return cloneHistogram(h)
	}
	shift := h.Scale - targetScale
	positiveOffset, positive := downscaleHistogramBuckets(h.PositiveOffset, h.PositiveBuckets, shift)
	negativeOffset, negative := downscaleHistogramBuckets(h.NegativeOffset, h.NegativeBuckets, shift)
	return &oracle.Histogram{
		Count: h.Count, Sum: h.Sum, Scale: targetScale, ZeroThreshold: h.ZeroThreshold, ZeroCount: h.ZeroCount,
		PositiveOffset: positiveOffset, PositiveBuckets: positive,
		NegativeOffset: negativeOffset, NegativeBuckets: negative,
	}
}

func downscaleHistogramBuckets(offset int32, buckets []float64, shift int32) (int32, []float64) {
	if len(buckets) == 0 {
		return offset, nil
	}
	start := offset >> shift
	end := (int64(offset) + int64(len(buckets)) - 1) >> shift
	downscaled := make([]float64, len(buckets))
	for i, value := range buckets {
		downscaled[((int64(offset)+int64(i))>>shift)-int64(start)] += value
	}
	return start, downscaled[:end-int64(start)+1]
}

func cloneHistogram(h *oracle.Histogram) *oracle.Histogram {
	return &oracle.Histogram{
		Count: h.Count, Sum: h.Sum, Scale: h.Scale, ZeroThreshold: h.ZeroThreshold, ZeroCount: h.ZeroCount,
		PositiveOffset: h.PositiveOffset, PositiveBuckets: append([]float64(nil), h.PositiveBuckets...),
		NegativeOffset: h.NegativeOffset, NegativeBuckets: append([]float64(nil), h.NegativeBuckets...),
	}
}

func addHistogramBuckets(leftOffset int32, left []float64, rightOffset int32, right []float64) (int32, []float64) {
	if len(left) == 0 {
		return rightOffset, append([]float64(nil), right...)
	}
	if len(right) == 0 {
		return leftOffset, append([]float64(nil), left...)
	}
	offset := min(leftOffset, rightOffset)
	end := max(int64(leftOffset)+int64(len(left)), int64(rightOffset)+int64(len(right)))
	buckets := make([]float64, len(left)+len(right))
	for i, value := range left {
		buckets[leftOffset-offset+int32(i)] += value
	}
	for i, value := range right {
		buckets[rightOffset-offset+int32(i)] += value
	}
	return offset, buckets[:end-int64(offset)]
}

// exactMetricNameSelectors returns the Prometheus-normalized names selected
// through an exact __name__ matcher. Cerberus exposes a native histogram's
// documented `_count` and `_sum` float companions only to a selector pinning
// the companion's name; every other selector reads the native histogram.
func exactMetricNameSelectors(expr string) map[string]bool {
	p := promparse.New()
	e, err := p.ParseExpr(expr)
	if err != nil {
		return nil
	}
	selectors := map[string]bool{}
	parser.Inspect(e, func(node parser.Node, _ []parser.Node) error {
		vs, ok := node.(*parser.VectorSelector)
		if !ok {
			return nil
		}
		for _, m := range vs.LabelMatchers {
			if m.Name == promNameLabel && m.Type == labels.MatchEqual {
				selectors[m.Value] = true
			}
		}
		return nil
	})
	return selectors
}

// infoSecondArgHistogramMatchers returns the __name__ matchers inside every
// info(...) call's second-argument selector in expr.
//
// info() never reads that argument's VALUE — only the identity-label join
// uses it (see info_second_arg_exp_histogram.txtar and its regex sibling,
// info_second_arg_exp_histogram_regex.txtar) — and real Prometheus's own
// info() implementation rejects a histogram-valued second-arg sample
// outright ("this should be an info metric, with float samples"). A metric
// name reached only through one of these matchers is therefore loaded by
// [readSeededNativeHistograms] as info()'s own float companion (the row's
// raw Count), never as a genuine Histogram value, regardless of whether the
// matcher that names it is an exact __name__ match or a regex — mirroring
// cerberus's own lowering, which projects `toFloat64(Count) AS Value` for
// this selector shape either way.
func infoSecondArgHistogramMatchers(expr string) ([]*labels.Matcher, error) {
	p := promparse.New()
	e, err := p.ParseExpr(expr)
	if err != nil {
		return nil, err
	}
	var matchers []*labels.Matcher
	parser.Inspect(e, func(node parser.Node, _ []parser.Node) error {
		call, ok := node.(*parser.Call)
		if !ok || call.Func.Name != "info" || len(call.Args) < 2 {
			return nil
		}
		sel, ok := call.Args[1].(*parser.VectorSelector)
		if !ok {
			return nil
		}
		for _, m := range sel.LabelMatchers {
			if m.Name == promNameLabel {
				matchers = append(matchers, m)
			}
		}
		return nil
	})
	return matchers, nil
}

func (r storedNameIndex) record(labels map[string]string, name string) error {
	key := labelKey(labels)
	if existing, ok := r.bySeries[key]; ok && existing != name {
		return fmt.Errorf(
			"stored metric names %q and %q normalize to the same Prometheus series %s", existing, name, key,
		)
	}
	r.bySeries[key] = name
	return nil
}

// compareAgainstReference is the assertion itself. See
// [comparesTimestamps] for which axes participate and why.
func compareAgainstReference(
	t *testing.T, c *Case, p *Parity, rt *RoundTripSections, sc sampleColumns,
	got []referenceSample, compareTimestamps bool, query string,
) error {
	t.Helper()

	want, err := referenceShapeOfExpectedRows(rt, sc)
	if err != nil {
		return err
	}

	// got arrives sorted by the reference oracle's OWN canonicalisation
	// (Prometheus's `labels.Labels.String()`, e.g. Evaluate's sortResults),
	// not cerberus's labelKey. The two disagree on where an EMPTY label set
	// sorts relative to a non-empty one: Prometheus's bracketed form "{}"
	// sorts after "{job=...}" (`}` > `j`), while labelKey's plain "" sorts
	// before "job=...". referenceShapeOfExpectedRows above sorts want with
	// labelKey, so re-sorting got the same way here is what keeps the
	// position-wise comparison below meaningful whenever one side of a
	// query (e.g. an `or` between a `sum by(...)` branch and a
	// no-group-by branch) mixes an empty and a non-empty label set in one
	// answer — the case that first exposed the mismatch.
	sort.SliceStable(got, func(i, j int) bool {
		if ki, kj := labelKey(got[i].Labels), labelKey(got[j].Labels); ki != kj {
			return ki < kj
		}
		return got[i].TMillis < got[j].TMillis
	})

	if len(got) != len(want) {
		return parityDisagreement(fmt.Errorf(
			"reference engine returned %d sample(s), cerberus %d.\n"+
				"  reference: %v\n  cerberus:  %v\n"+
				"This is a real disagreement about the answer, not a golden to regenerate — "+
				"there is no update path for this check",
			len(got), len(want), got, want,
		))
	}

	var disagreements []error
	for i := range got {
		g, w := got[i], want[i]
		if labelKey(g.Labels) != labelKey(w.Labels) {
			disagreements = append(disagreements, parityDisagreement(fmt.Errorf(
				"sample %d: labels differ\n  reference: %v\n  cerberus:  %v", i, g.Labels, w.Labels,
			)))
			continue
		}
		if err := compareSampleValue(g, w); err != nil {
			disagreements = append(disagreements, parityDisagreement(fmt.Errorf("sample %d (%v): %w", i, g.Labels, err)))
		}
		if compareTimestamps && g.TMillis != w.TMillis {
			disagreements = append(disagreements, parityDisagreement(fmt.Errorf(
				"sample %d (%v): timestamp differs\n  reference: %d\n  cerberus:  %d",
				i, g.Labels, g.TMillis, w.TMillis,
			)))
		}
	}

	if err := checkZeroBucketScope(c, p, rt, query, got); err != nil {
		return err
	}

	if !p.ComparesInFull() {
		t.Logf("fixture %s compared with scope %q", c.Name, p.Scope)
	}
	return errors.Join(disagreements...)
}

// histogramRowValuePlaceholder is what cerberus's histogram-shaped
// projection puts in its `Value` column. A histogram sample HAS no float
// value in either data model, so the column is filled with a constant to
// keep every projection the same width; the emitter spells that constant
// `0 AS Value`.
const histogramRowValuePlaceholder = 0.0

// compareSampleValue checks the two answers' values agree, dispatching on
// which KIND of value each side reported.
//
// A histogram-valued reference answer and a float-valued one are not
// comparable, and this is where that stops being silent. Before native
// histograms could be carried at all, the reference side simply refused
// to produce one; now that it can, the mismatch has to be caught here
// instead — a reference histogram compared against cerberus's Value
// column would be compared against the placeholder below, which agrees
// with nothing and means nothing.
//
// When both sides ARE histograms the placeholder is asserted rather than
// ignored, so a projection that started reporting something real in that
// column turns this red instead of having it quietly dropped.
//
// # Why there is exactly one float comparator, and no way for a fixture to
// pick another
//
// Every float pair goes through [oracle.EqualValues], whose one relative
// tolerance is derived, where it is declared, from the arithmetic it covers:
// cerberus accumulates in ClickHouse and the reference accumulates in Go,
// and floating-point addition is not associative, so the same samples folded
// in two different orders land a few ULPs apart. That is a property of the
// COMPARISON, not of any fixture and not of any one function, so it is
// applied uniformly here rather than selected per query shape.
//
// Nothing in a fixture's `-- parity --` section can reach it. That is
// deliberate: a new required `parity:` key was considered and rejected —
// LoadParity treats every vocabulary key as required on every enrolled
// fixture (see parity.go), so adding one would force an edit onto all the
// already-enrolled fixtures for a property none of them individually has.
// Reusing `scope:` was rejected too: its own doc comment is explicit that
// scope excludes a named AXIS of the answer and "is NOT a tolerance knob",
// which a numeric tolerance plainly is, and bending it to fit would be the
// exact allow-list-in-disguise shape invariant 7 forbids.
func compareSampleValue(reference, cerberus referenceSample) error {
	switch {
	case reference.Histogram != nil && cerberus.Histogram != nil:
		if !oracle.EqualHistograms(reference.Histogram, cerberus.Histogram) {
			return fmt.Errorf(
				"histogram differs\n  reference: %+v\n  cerberus:  %+v",
				reference.Histogram, cerberus.Histogram,
			)
		}
		if cerberus.Value != histogramRowValuePlaceholder {
			return fmt.Errorf(
				"answer is histogram-valued, so its %s column should carry the placeholder %v, "+
					"but cerberus reported %v", colValue, histogramRowValuePlaceholder, cerberus.Value,
			)
		}
		return nil
	case reference.Histogram != nil:
		return fmt.Errorf(
			"the reference engine answered with a native histogram (%+v) and cerberus with the "+
				"float %v; the two are different kinds of answer, not two values to compare",
			reference.Histogram, cerberus.Value,
		)
	case cerberus.Histogram != nil:
		return fmt.Errorf(
			"cerberus answered with a native histogram (%+v) and the reference engine with the "+
				"float %v; the two are different kinds of answer, not two values to compare",
			cerberus.Histogram, reference.Value,
		)
	default:
		if !oracle.EqualValues(reference.Value, cerberus.Value) {
			return fmt.Errorf(
				"value differs\n  reference: %v\n  cerberus:  %v", reference.Value, cerberus.Value,
			)
		}
		return nil
	}
}

// arity is the number of columns a row must have for every located
// Sample field to be in range.
func (sc sampleColumns) arity() int {
	n := 0
	idxs := append([]int{sc.name, sc.attrs, sc.ts, sc.value, sc.mixedIsHistogram}, sc.hist.indices()...)
	for _, idx := range idxs {
		if idx+1 > n {
			n = idx + 1
		}
	}
	return n
}

// labelKey renders a label set as a stable, comparable string. Both sides
// are keyed through this one function so series identity can never differ
// by map iteration order or by formatting.
func labelKey(lbls map[string]string) string {
	keys := make([]string, 0, len(lbls))
	for k := range lbls {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(lbls[k])
	}
	return b.String()
}

// classicHistogramTable is the OTel-CH table holding explicit-bounds
// histograms. It is read separately from [seededMetricsTables] because its
// rows are not samples: one row is a whole histogram.
const classicHistogramTable = "otel_metrics_histogram"

// The classic-histogram bucket columns. A fixture that reads only a
// histogram's _count and _sum declares neither, and its rows then carry no
// finite buckets — see [arrayColumnProjection].
const (
	colBucketCounts   = "BucketCounts"
	colExplicitBounds = "ExplicitBounds"
)

// The Prometheus series a classic histogram is exposed as, and the label
// carrying a bucket's upper bound.
const (
	bucketSuffix   = "_bucket"
	countSuffix    = "_count"
	sumSuffix      = "_sum"
	leLabel        = "le"
	positiveInfSTR = "+Inf"
)

// readSeededClassicHistograms explodes each seeded explicit-bounds
// histogram row into the float series Prometheus represents it as.
//
// # Why this needs no new oracle shape
//
// A classic histogram IS a set of plain float series in Prometheus's data
// model: `<name>_bucket` carrying an `le` label per boundary, plus
// `<name>_count` and `<name>_sum`. The reference engine has always been
// able to express that, and cerberus emits exactly those series from this
// table — so the only thing that was missing was a reader. Nothing about
// [oracle.Series] or the comparator changes, and native histograms (whose
// reference answer is a FloatHistogram rather than a float) remain out of
// reach for a genuinely different reason.
//
// # The two translations that are not identity
//
// OTel stores BucketCounts PER BUCKET; Prometheus's `le` series are
// CUMULATIVE, so the counts are accumulated as the bounds are walked. And
// BucketCounts carries one more entry than ExplicitBounds — the overflow
// bucket above the last boundary — which is Prometheus's `le="+Inf"`.
//
// A fixture that never created the table is not an error: most of the
// corpus seeds only the tables its own query needs. A failing query over a
// table the fixture did create is (see [querySeededTable]).
func readSeededClassicHistograms(
	db *sql.DB, rt *RoundTripSections, allow resourceAllowlist, byKey map[string]*oracle.Series,
	storedNames *storedNameIndex, deltaSeries map[string]bool,
) error {
	seedCols := testsql.SeedTableColumns(rt.Seed)[classicHistogramTable]

	//nolint:gosec // every fragment is chosen from this file's own
	// constants, keyed off the seed's declared columns.
	q := "SELECT MetricName, toJSONString(Attributes), " +
		resourceAttributesProjection(seedCols) + ", " + serviceNameProjection(seedCols) + ", " +
		"toUnixTimestamp64Milli(TimeUnix), " + temporalityProjection(seedCols) + ", Count, Sum, " +
		arrayColumnProjection(seedCols, colBucketCounts) + ", " +
		arrayColumnProjection(seedCols, colExplicitBounds) + ", " + flagsProjection(seedCols) + " " +
		"FROM " + classicHistogramTable + " ORDER BY MetricName, TimeUnix"
	rows, ok, err := querySeededTable(db, classicHistogramTable, q)
	if err != nil || !ok {
		return err
	}
	defer func() { _ = rows.Close() }()

	countDeclared := hasColumn(seedCols, colCount)
	// seenBounds records, per histogram series, every `le` its rows have
	// carried so far: a stale-marker row has no bucket layout of its own,
	// and the scrape it was translated from staled every bucket series the
	// target exposed.
	seenBounds := map[string]map[string]bool{}
	for rows.Next() {
		var name, attrsJSON, resAttrsJSON, serviceName, countsJSON, boundsJSON string
		var tsMillis, temporality int64
		var count, sum float64
		var flags uint32
		if err := rows.Scan(
			&name, &attrsJSON, &resAttrsJSON, &serviceName, &tsMillis, &temporality,
			&count, &sum, &countsJSON, &boundsJSON, &flags,
		); err != nil {
			return err
		}
		base, err := labelsFromSeededRow("", attrsJSON, resAttrsJSON, serviceName, allow)
		if err != nil {
			return err
		}
		histKey := seriesKey(base, name, nil)
		if seenBounds[histKey] == nil {
			seenBounds[histKey] = map[string]bool{}
		}
		if flags&otelNoRecordedValueFlag != 0 {
			if err := appendClassicStaleMarker(byKey, storedNames, base, name, seenBounds[histKey], tsMillis); err != nil {
				return err
			}
			continue
		}
		var counts, bounds []float64
		if err := json.Unmarshal([]byte(countsJSON), &counts); err != nil {
			return fmt.Errorf("decode BucketCounts %q: %w", countsJSON, err)
		}
		if err := json.Unmarshal([]byte(boundsJSON), &bounds); err != nil {
			return fmt.Errorf("decode ExplicitBounds %q: %w", boundsJSON, err)
		}
		// OTel's canonical shape carries one more count than bound — the
		// overflow bucket above the last boundary. The corpus also seeds
		// the equal-length shape, which simply states no overflow bucket.
		// Both are well defined here because Prometheus's `+Inf` bucket is
		// the total Count either way; anything else is a seed whose
		// buckets cannot be read at all.
		if len(counts) != len(bounds) && len(counts) != len(bounds)+1 {
			return fmt.Errorf(
				"histogram %s has %d BucketCounts and %d ExplicitBounds; a bucket series can only "+
					"be reconstructed when the counts match the bounds, with or without a trailing "+
					"overflow bucket", name, len(counts), len(bounds),
			)
		}
		if !countDeclared {
			// Cerberus derives a classic histogram's total from its per-bucket
			// counts when the physical Count column is absent. The seed DDL
			// backfill is zero only to keep INSERT arity valid, not data.
			count = totalClassicHistogramObservations(counts)
		}

		cumulative := 0.0
		for i, bound := range bounds {
			seenBounds[histKey][formatBucketBound(bound)] = true
			cumulative += counts[i]
			if err := appendPoint(byKey, storedNames, base, name+bucketSuffix,
				map[string]string{leLabel: formatBucketBound(bound)}, tsMillis, cumulative); err != nil {
				return err
			}
			markDeltaSeries(deltaSeries, seriesKey(base, name+bucketSuffix,
				map[string]string{leLabel: formatBucketBound(bound)}), temporality)
		}
		if err := appendPoint(byKey, storedNames, base, name+bucketSuffix,
			map[string]string{leLabel: positiveInfSTR}, tsMillis, count); err != nil {
			return err
		}
		markDeltaSeries(deltaSeries, seriesKey(base, name+bucketSuffix,
			map[string]string{leLabel: positiveInfSTR}), temporality)
		if err := appendPoint(byKey, storedNames, base, name+countSuffix, nil, tsMillis, count); err != nil {
			return err
		}
		markDeltaSeries(deltaSeries, seriesKey(base, name+countSuffix, nil), temporality)
		if err := appendPoint(byKey, storedNames, base, name+sumSuffix, nil, tsMillis, sum); err != nil {
			return err
		}
		markDeltaSeries(deltaSeries, seriesKey(base, name+sumSuffix, nil), temporality)
	}
	return rows.Err()
}

// appendClassicStaleMarker writes the stale marker a classic histogram's
// NoRecordedValue row stands for into every float series the histogram
// exposes: each `_bucket` series the histogram has carried (the bounds in
// les, plus `+Inf`), `_count` and `_sum`.
func appendClassicStaleMarker(
	byKey map[string]*oracle.Series, storedNames *storedNameIndex, base map[string]string,
	name string, les map[string]bool, tsMillis int64,
) error {
	stale := math.Float64frombits(value.StaleNaN)
	bucketLes := make([]string, 0, len(les)+1)
	for le := range les {
		bucketLes = append(bucketLes, le)
	}
	bucketLes = append(bucketLes, positiveInfSTR)
	for _, le := range bucketLes {
		if err := appendPoint(byKey, storedNames, base, name+bucketSuffix,
			map[string]string{leLabel: le}, tsMillis, stale); err != nil {
			return err
		}
	}
	for _, suffix := range []string{countSuffix, sumSuffix} {
		if err := appendPoint(byKey, storedNames, base, name+suffix, nil, tsMillis, stale); err != nil {
			return err
		}
	}
	return nil
}

func totalClassicHistogramObservations(counts []float64) float64 {
	total := 0.0
	for _, count := range counts {
		total += count
	}
	return total
}

// formatBucketBound renders a bucket boundary the way the `le` label
// spells it.
//
// The reference is Prometheus's own OTLP receiver — the code that turns
// the SAME OTel explicit-bucket histogram into classic
// `<name>_bucket{le="…"}` series — which stamps the bound with
// `strconv.FormatFloat(bound, 'f', -1, 64)`
// (`storage/remote/otlptranslator/prometheusremotewrite/helper.go`), and
// cerberus's emitter reproduces that verb in
// internal/promql.promFixedFloatStringExpr.
//
// It deliberately does NOT read "whatever ClickHouse's toString spells".
// That was the previous justification, and it was circular: the oracle
// agreed with the emitter by construction, so no fixture could ever have
// caught the emitter disagreeing with Prometheus. It also picked the
// wrong verb ('g'), whose shortest form switches to exponent notation
// once the decimal exponent leaves [-4, 6) — so a 1e6 bound would have
// been spelled `1e+06` here and `1000000` by both Prometheus and
// cerberus.
func formatBucketBound(bound float64) string {
	return strconv.FormatFloat(bound, 'f', -1, 64)
}

// appendPoint adds one sample to the series identified by the base label
// set plus __name__ and any extra labels, creating the series on first
// sight. The base map is never mutated: several synthesised series share
// one row's labels.
func appendPoint(
	byKey map[string]*oracle.Series, storedNames *storedNameIndex, base map[string]string,
	name string, extra map[string]string, tsMillis int64, value float64,
) error {
	lbls := seriesLabels(base, name, extra)
	if err := storedNames.record(lbls, name); err != nil {
		return err
	}

	key := labelKey(lbls)
	s, ok := byKey[key]
	if !ok {
		s = &oracle.Series{Labels: lbls}
		byKey[key] = s
	}
	s.Points = append(s.Points, oracle.Point{TMillis: tsMillis, Value: value})
	return nil
}

func seriesKey(base map[string]string, name string, extra map[string]string) string {
	return labelKey(seriesLabels(base, name, extra))
}

func seriesLabels(base map[string]string, name string, extra map[string]string) map[string]string {
	lbls := make(map[string]string, len(base)+len(extra)+1)
	maps.Copy(lbls, base)
	maps.Copy(lbls, extra)
	lbls[promNameLabel] = normalizeMetricName(name)
	return lbls
}

// The OTel-CH columns beyond Attributes that carry Prometheus labels, and
// the service-name key they resolve to.
const (
	colResourceAttributes = "ResourceAttributes"
	colServiceName        = "ServiceName"
	serviceNameLabel      = "service_name"
	serviceNameOTelKey    = "service.name"
)

// resourceAllowlist narrows which ResourceAttributes keys become labels.
// A nil allowlist promotes every key, which is the schema default —
// the allowlist is opt-IN narrowing, not opt-in enabling.
type resourceAllowlist map[string]bool

// resourceLabelAllowlist reads the fixture's own `resource_labels:`
// section, the same section the lowering harness uses to override the
// schema's promotion allowlist. Reading it here keeps the two sides
// looking at ONE declaration of which resource keys are labels; a fixture
// that narrows the set for the lowering but not for the reference would
// diverge on label sets for a reason unrelated to its query.
func resourceLabelAllowlist(c *Case) resourceAllowlist {
	body, ok := c.Section("resource_labels")
	if !ok {
		return nil
	}
	allow := resourceAllowlist{}
	for line := range strings.SplitSeq(body, "\n") {
		if key := strings.TrimSpace(line); key != "" {
			allow[key] = true
		}
	}
	return allow
}

// resourceAttributesProjection / serviceNameProjection select a column the
// seed may not have declared.
//
// The corpus's seeds are minimal — each declares only the columns its own
// query needs — so a fixture whose gauge table is (MetricName, Attributes,
// TimeUnix, Value) has no ResourceAttributes and no ServiceName to read.
// Substituting the empty literal keeps one reader able to serve every
// seed, and an absent column and an empty one mean the same thing to the
// promotion below.
func resourceAttributesProjection(seedCols []string) string {
	if !hasColumn(seedCols, colResourceAttributes) {
		return "'{}'"
	}
	return "toJSONString(" + colResourceAttributes + ")"
}

func serviceNameProjection(seedCols []string) string {
	if !hasColumn(seedCols, colServiceName) {
		return "''"
	}
	return "toString(" + colServiceName + ")"
}

const colFlags = "Flags"

const (
	colAggregationTemporality         = "AggregationTemporality"
	deltaAggregationTemporality int64 = 1
)

// flagsProjection reads the OTel data-point Flags column, or 0 (no flag
// set) for a seed that declares none.
func flagsProjection(seedCols []string) string {
	if !hasColumn(seedCols, colFlags) {
		return "toUInt32(0)"
	}
	return "toUInt32(" + colFlags + ")"
}

func temporalityProjection(seedCols []string) string {
	if !hasColumn(seedCols, colAggregationTemporality) {
		return "toInt64(0)"
	}
	return "toInt64(" + colAggregationTemporality + ")"
}

func markDeltaSeries(deltaSeries map[string]bool, key string, temporality int64) {
	if temporality == deltaAggregationTemporality {
		deltaSeries[key] = true
	}
}

// querySeededTable runs a seed reader's reference query q against table.
// It reports false, with no rows and no error, when the fixture's database
// holds no such table: most fixtures seed only the tables their own query
// needs. When the table exists, a failing query is an error naming q,
// never an empty reference.
func querySeededTable(db *sql.DB, table, q string) (*sql.Rows, bool, error) {
	var tables uint64
	if err := db.QueryRow(
		"SELECT count() FROM system.tables WHERE database = currentDatabase() AND name = ?", table,
	).Scan(&tables); err != nil {
		return nil, false, fmt.Errorf("look up seeded table %s: %w", table, err)
	}
	if tables == 0 {
		return nil, false, nil
	}
	rows, err := db.Query(q)
	if err != nil {
		return nil, false, fmt.Errorf("reference query over seeded table %s failed: %w\n--- query ---\n%s", table, err, q)
	}
	return rows, true, nil
}

func hasColumn(cols []string, want string) bool {
	for _, col := range cols {
		if strings.EqualFold(col, want) {
			return true
		}
	}
	return false
}

// sanitizeLabelName rewrites an OTel key into the Prometheus label name it
// is exposed as: every character outside [a-zA-Z0-9_] becomes '_', so
// `k8s.namespace.name` is addressable as `k8s_namespace_name`.
func sanitizeLabelName(key string) string {
	var b strings.Builder
	b.Grow(len(key))
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// normalizeMetricName expresses the OTel-to-Prometheus metric-name mapping
// independently for the reference engine's input data. It deliberately does
// not import internal/api/format: sharing the production implementation would
// prevent the parity check from detecting a lowering that exposes a different
// metric name.
func normalizeMetricName(name string) string {
	if name == "" {
		return ""
	}

	out := make([]byte, 0, len(name)+1)
	if name[0] >= '0' && name[0] <= '9' {
		out = append(out, '_')
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == ':':
			out = append(out, c)
		default:
			out = append(out, '_')
		}
	}
	return string(out)
}

// labelsFromSeededRow builds the reference-engine label set for one seeded
// row: the resource labels, overlaid by the metric attributes, plus
// service_name and __name__.
//
// # Why the translator has to do this at all
//
// A series' IDENTITY is a data-model fact, not a query-semantics one. OTel
// spreads a metric's labels across three columns — Attributes,
// ResourceAttributes and the dedicated ServiceName — while Prometheus has
// one flat label set and no notion of a resource. Something has to map
// between them, and both sides must reach the same answer or there is no
// series to align and every comparison degenerates into "the two engines
// returned different series".
//
// Reading only Attributes, as this did before, was not a neutral choice:
// it meant the reference engine could not see the labels cerberus promotes
// from the other two columns, so `sum by (service_name) (...)` grouped
// three ways on cerberus's side and one way on the reference's. That is
// not a disagreement about the query — it is the oracle being shown
// different data.
//
// # What this does and does not check
//
// The rule below is written out here rather than imported, because the
// oracle side may not link internal/schema. It is an independent
// expression of the same documented mapping, not a call into cerberus's,
// so a cerberus lowering that DEVIATES from that mapping — stops promoting
// ServiceName, sanitizes a key differently, resolves a collision the other
// way — makes the two label sets disagree and fails here.
//
// What no amount of independence can catch is a misconception SHARED by
// both: if the documented mapping is itself wrong, both sides implement
// the same wrong thing and agree. That axis belongs to the live
// compatibility harness, which compares against a real Prometheus fed by
// the real exporter rather than against a reading of the same spec.
func labelsFromSeededRow(
	metricName, attrsJSON, resAttrsJSON, serviceName string, allow resourceAllowlist,
) (map[string]string, error) {
	resAttrs, err := decodeAttributes(resAttrsJSON)
	if err != nil {
		return nil, err
	}
	attrs, err := decodeAttributes(attrsJSON)
	if err != nil {
		return nil, err
	}

	out := make(map[string]string, len(resAttrs)+len(attrs)+2)
	// Resource labels first: the metric's own attributes win a collision,
	// and service_name wins over both.
	for k, v := range resAttrs {
		if k == serviceNameOTelKey || k == serviceNameLabel {
			continue
		}
		if allow != nil && !allow[k] {
			continue
		}
		out[sanitizeLabelName(k)] = v
	}
	for k, v := range attrs {
		out[sanitizeLabelName(k)] = v
	}
	if serviceName != "" {
		out[serviceNameLabel] = serviceName
	}
	if metricName != "" {
		out[promNameLabel] = normalizeMetricName(metricName)
	}
	return out, nil
}

func decodeAttributes(attrsJSON string) (map[string]string, error) {
	attrs := map[string]string{}
	if trimmed := strings.TrimSpace(attrsJSON); trimmed != "" && trimmed != "{}" {
		if err := json.Unmarshal([]byte(trimmed), &attrs); err != nil {
			return nil, fmt.Errorf("decode attributes %q: %w", attrsJSON, err)
		}
	}
	return attrs, nil
}

// promNameLabel is Prometheus's metric-name label.
const promNameLabel = "__name__"

// The column names cerberus projects for each field of a Sample. They are
// the emitter's own aliases, so locating a field by name rather than by
// position is reading the projection's own labelling rather than assuming
// one.
const (
	colMetricName = "MetricName"
	colAttributes = "Attributes"
	colAnchorTS   = "anchor_ts"
	colTimeUnix   = "TimeUnix"
	colValue      = "Value"
)

// sampleColumns is where each field of a Sample sits inside one
// `expected_rows:` row, or -1 when the projection does not carry it.
//
// # Why this is resolved by NAME and not by position
//
// The corpus projects five distinct column layouts, not one. The canonical
// `(MetricName, Attributes, TimeUnix, Value)` covers most fixtures, but an
// instant aggregation drops the two columns its result has no use for and
// projects `(Attributes, Value)`, and a subquery interposes its own
// `anchor_ts` between them. Pinning field positions therefore excluded
// every aggregation and every subquery from the parity layer — over a
// hundred fixtures — for a reason that had nothing to do with whether
// their answer could be checked, since a label set and a value is all the
// comparison needs.
//
// Resolving by name also fails LOUDLY on a projection this layer genuinely
// cannot read: a metadata catalog query projects a single `value` column
// that is a label value, not a sample, and no positional rule
// distinguishes that from a one-column sample projection.
type sampleColumns struct {
	name  int
	attrs int
	ts    int
	value int

	// hist locates the native-histogram fields, or is nil when the
	// projection answers with plain floats. See [locateHistogramColumns].
	hist *histogramColumns

	// mixedIsHistogram locates [colSetOpMixedIsHistogram], or is -1 when
	// the projection carries no such discriminator — every fixture except
	// a Mixed VectorSetOr (cerberus issue #2330), whose hist columns are
	// real on some rows and placeholders on others.
	mixedIsHistogram int
}

// locateSampleColumns maps a projection's column names onto the Sample
// fields the comparison needs.
//
// Attributes and Value are required: without a label set there is no
// series identity to align the two answers on, and without a value there
// is nothing to compare. MetricName and TimeUnix are optional — a function
// that drops `__name__` projects no MetricName, and an instant query's
// timestamps do not participate in the comparison at all (see
// [comparesTimestamps]). When TimeUnix is absent, anchor_ts is the range
// answer's timestamp before the HTTP handler's Sample projection renames it
// to TimeUnix. If both are present, TimeUnix remains authoritative and
// anchor_ts is only subquery scaffolding.
func locateSampleColumns(cols []string) (sampleColumns, error) {
	sc := sampleColumns{name: -1, attrs: -1, ts: -1, value: -1, mixedIsHistogram: -1}
	anchorTS, resourceAttrs := -1, -1
	for i, col := range cols {
		switch col {
		case colMetricName:
			sc.name = i
		case colAttributes:
			sc.attrs = i
		case colResourceAttributes:
			resourceAttrs = i
		case colAnchorTS:
			anchorTS = i
		case colTimeUnix:
			sc.ts = i
		case colValue:
			sc.value = i
		case colSetOpMixedIsHistogram:
			sc.mixedIsHistogram = i
		}
	}
	if sc.ts < 0 {
		sc.ts = anchorTS
	}
	// colResourceAttributes is the SECOND name the emitter gives the
	// label column, and it is a LogQL fact rather than a schema one.
	// LogQL's windowless range-aggregation path groups by the label map
	// it has just computed — the stream labels with `detected_level`
	// folded in — and projects that map under the resource-attribute
	// column's own name instead of re-aliasing it to Attributes, since
	// the Loki handler reads it back by that name. So `count_over_time`
	// answers with (ResourceAttributes, Value) where an AGGREGATED LogQL
	// query answers with (MetricName, Attributes, TimeUnix, Value).
	//
	// Both spellings mean the same field. Attributes stays authoritative
	// when a projection carries both, the same precedence colTimeUnix
	// has over colAnchorTS.
	if sc.attrs < 0 {
		sc.attrs = resourceAttrs
	}
	if sc.attrs < 0 || sc.value < 0 {
		return sc, fmt.Errorf(
			"projection (%s) carries no %s and/or no %s column, so it is not a Sample-shaped "+
				"answer; this fixture's result cannot be parity-checked at the row layer",
			strings.Join(cols, ", "), colAttributes, colValue,
		)
	}
	hist, err := locateHistogramColumns(cols)
	if err != nil {
		return sc, err
	}
	sc.hist = hist
	return sc, nil
}

// referenceShapeOfExpectedRows converts cerberus's `expected_rows:` into
// the same flat shape the oracle returns, so the two can be compared
// element-wise.
//
// It errors rather than skipping on a row it cannot interpret. A fixture
// whose projection is not the canonical four-column Sample shape cannot be
// parity-checked at this layer, and silently comparing nothing would be
// the hollow green this mechanism exists to prevent.
func referenceShapeOfExpectedRows(rt *RoundTripSections, sc sampleColumns) ([]referenceSample, error) {
	out := make([]referenceSample, 0, len(rt.ExpectedRows))
	for i, row := range rt.ExpectedRows {
		if got, want := len(row), sc.arity(); got < want {
			return nil, fmt.Errorf(
				"expected_rows[%d] has %d column(s), too few for the projection this fixture "+
					"emits, whose Sample fields reach column %d", i, got, want,
			)
		}
		var name string
		var err error
		if sc.name >= 0 {
			if name, err = rowString(row[sc.name], i, colMetricName); err != nil {
				return nil, err
			}
		}
		attrs, err := rowAttrs(row[sc.attrs], i)
		if err != nil {
			return nil, err
		}
		var ts int64
		if sc.ts >= 0 {
			if ts, err = rowTimeMillis(row[sc.ts], i); err != nil {
				return nil, err
			}
		}
		value, err := rowFloat(row[sc.value], i)
		if err != nil {
			return nil, err
		}

		var hist *oracle.Histogram
		if sc.hist != nil {
			// A Mixed VectorSetOr's projection (cerberus issue #2330)
			// carries all nine Histogram* columns on EVERY row — real on
			// the histogram-shaped arm's rows, typed placeholders on the
			// float arm's — so their mere presence doesn't mean this row
			// is histogram-valued. Only build hist when there's no such
			// discriminator (every other histogram-shaped projection,
			// which is homogeneously histogram-valued) or the
			// discriminator says this row is real.
			rowIsHistogram := true
			if sc.mixedIsHistogram >= 0 {
				disc, derr := rowInt32(row[sc.mixedIsHistogram], i, colSetOpMixedIsHistogram)
				if derr != nil {
					return nil, derr
				}
				rowIsHistogram = disc != 0
			}
			if rowIsHistogram {
				if hist, err = histogramFromExpectedRow(row, sc.hist, i); err != nil {
					return nil, err
				}
			}
		}

		lbls := make(map[string]string, len(attrs)+1)
		maps.Copy(lbls, attrs)
		if name != "" {
			// The wire layer answers every series under its Prometheus
			// spelling, whichever stored spelling the row carries, so
			// the name is compared in that spelling.
			lbls[promNameLabel] = normalizeMetricName(name)
		}
		out = append(out, referenceSample{
			Labels: lbls, TMillis: ts, Value: value, Histogram: hist,
		})
	}

	sort.SliceStable(out, func(i, j int) bool {
		if ki, kj := labelKey(out[i].Labels), labelKey(out[j].Labels); ki != kj {
			return ki < kj
		}
		return out[i].TMillis < out[j].TMillis
	})
	return out, nil
}

func rowString(cell any, row int, col string) (string, error) {
	s, ok := cell.(string)
	if !ok {
		return "", fmt.Errorf("expected_rows[%d].%s is %T, want string", row, col, cell)
	}
	return s, nil
}

func rowAttrs(cell any, row int) (map[string]string, error) {
	m, ok := cell.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected_rows[%d].Attributes is %T, want an object", row, cell)
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("expected_rows[%d].Attributes[%q] is %T, want string", row, k, v)
		}
		out[k] = s
	}
	return out, nil
}

// rowTimeMillis reads a TimeUnix cell: an RFC3339 string, the form a
// DateTime64 column takes, or a number of Unix milliseconds, the form an
// Int64 column takes for an instant no DateTime64(9) holds.
func rowTimeMillis(cell any, row int) (int64, error) {
	switch v := cell.(type) {
	case float64:
		return int64(v), nil
	case json.Number:
		ms, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("expected_rows[%d].TimeUnix %q: %w", row, v.String(), err)
		}
		return ms, nil
	}
	s, ok := cell.(string)
	if !ok {
		return 0, fmt.Errorf("expected_rows[%d].TimeUnix is %T, want an RFC3339 string or Unix milliseconds", row, cell)
	}
	ts, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0, fmt.Errorf("expected_rows[%d].TimeUnix %q: %w", row, s, err)
	}
	return ts.UnixMilli(), nil
}

func rowFloat(cell any, row int) (float64, error) {
	switch v := cell.(type) {
	case float64:
		return v, nil
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0, fmt.Errorf("expected_rows[%d].Value %q: %w", row, v.String(), err)
		}
		return f, nil
	case string:
		f, ok := nonFiniteSentinel(v)
		if !ok {
			return 0, fmt.Errorf(
				"expected_rows[%d].Value is the string %q, which is not a number and not one of "+
					"the non-finite sentinels (%s, %s, %s)",
				row, v, sentinelNaN, sentinelPosInf, sentinelNegInf,
			)
		}
		return f, nil
	default:
		return 0, fmt.Errorf("expected_rows[%d].Value is %T, want a number", row, cell)
	}
}

// nonFiniteSentinel decodes the string spelling `expected_rows:` uses for a
// value JSON cannot represent — ±Inf and NaN — back into the float it
// stands for.
//
// This DECODES an encoding; it does not relax a comparison. The decoded
// float goes through the same [oracle.EqualValues] every other value does —
// and an infinity is compared there by identity, at no tolerance, so a
// fixture whose reference answer is +Inf still fails if
// cerberus answers -Inf or 3. Without it, every fixture whose honest answer
// is non-finite — a quantile with phi outside [0,1], a clamp against a NaN
// bound — is unreachable by the parity check purely because of how JSON
// spells infinity, which would silently confine the check to the fixtures
// least likely to expose an edge-case lowering bug.
func nonFiniteSentinel(s string) (float64, bool) {
	switch s {
	case sentinelNaN:
		return math.NaN(), true
	case sentinelPosInf, sentinelBareInf:
		return math.Inf(+1), true
	case sentinelNegInf:
		return math.Inf(-1), true
	}
	return 0, false
}
