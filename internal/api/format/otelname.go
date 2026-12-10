package format

import (
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// promLabelCandidateCache memoises [PromLabelToOTelCandidates] keyed by
// the verbatim input label. The same Prom-grammar names recur across
// every PromQL / LogQL matcher in every query the gateway serves
// (`service_name`, `cerberus_ql`, `http_request_method`, ...), and the
// powerset walk is the same pure function of the input every time. A
// per-input memo collapses the 64-candidate fan-out cost (allocate a
// 64-entry slice, walk `2^k` masks, copy + sort) to one `sync.Map`
// lookup on every call after the first.
//
// `sync.Map` is the right shape for this workload: writes happen once
// per distinct label (effectively at startup as queries warm the
// cache), reads happen every matcher in every query. The read path is
// lock-free in the common case where the entry is already populated.
// The cache holds `[]string` values directly — they are read-only by
// contract (callers may not mutate the returned slice; the existing
// callers iterate without modifying).
//
// Unknown labels (first encounter) still pay the powerset cost once,
// then become O(1) afterwards. There is no eviction — the label
// universe is bounded by what Grafana panels reference, which is in
// the low hundreds even for large deployments.
//
// The gate function [PromLabelNeedsDottedFallback] runs first in every
// caller (it short-circuits names that have no rewritable underscore),
// so the cache only ever populates entries for labels that actually
// need the powerset walk. Names like `job` / `__name__` never reach
// the cache.
var promLabelCandidateCache sync.Map // map[string][]string

// MaxRewritableUnderscores is the most rewritable underscores
// [PromLabelToOTelCandidates] enumerates every dot subset and separator
// zone of; past it, only the uniform expansions are candidates.
const MaxRewritableUnderscores = 6

// PromLabelToOTelCandidates returns the list of OTel-attribute-key
// candidates a Prom matcher name `s` could resolve to inside CH-stored
// rows. The first candidate is always `s` verbatim — the canonical
// Prom-grammar form callers already wrote. Subsequent candidates are
// the dotted re-expansions: every subset of the underscore positions
// in `s` is rewritten as a `.`, in order from "most underscores
// remain" to "every underscore is a dot". Leading underscores are
// preserved verbatim (Prom's `_1invalid` shape never came from a
// dotted form).
//
// Rationale: OTel writes attribute keys with dots (`service.name`,
// `cerberus.ql`, `http.request.method`). PR #657 normalised the
// WIRE-EMIT side so Grafana shows underscored aliases in the label
// picker, but the LOOKUP side of every PromQL matcher still hits
// `Attributes[<verbatim key>]`. When the user types `cerberus_ql`
// the lookup misses because the row's key is `cerberus.ql`. Listing
// all dotted re-expansions lets the caller emit a coalesce / if-chain
// against the Map so the lookup hits regardless of which form the
// data was written under.
//
// Ambiguity: `cerberus_query_total` could mean `cerberus.query.total`,
// `cerberus.query_total`, `cerberus_query.total`, or the original
// `cerberus_query_total`. The function enumerates every subset of the
// `_` positions as `.`; for `k` rewritable underscores it emits `2^k`
// candidates (deduped against `s` itself). To keep query SQL bounded
// the enumeration caps at `MaxRewritableUnderscores = 6`
// (`2^6 = 64` candidates). Beyond the cap the function falls back to
// the uniform endpoints (`s` verbatim, all-dots, all-slashes). Real-world
// OTel keys carry 1-4 dots; the cap only kicks in for pathological
// names.
//
// Slash separators (rc.8): OTelToPromMetric collapses `/` to `_` too, so
// a stored name can also be slashed — notably GCP Cloud Monitoring metric
// types, whose raw OTel name is `domain.parts/path/parts/leaf_name`, e.g.
// `cloudsql.googleapis.com/database/up`. A pure dot powerset never
// reconstructs the slash segments. Rather than enumerate the full 3^k
// `_`/`.`/`/` powerset (which triples the candidate count and inflates the
// /series metadata fan-out), we add only the BOUNDED zone variants that
// match real names' structure: contiguous DOTS (the dotted namespace),
// then contiguous SLASHES (the path), then contiguous UNDERSCORES (the
// leaf). For `k` positions that is the `(k+1)(k+2)/2` choices of two split
// points `0 ≤ i ≤ j ≤ k` — positions `[0,i)` become `.`, `[i,j)` become
// `/`, `[j,k)` stay `_`. Unioned with the dot powerset this stays well
// under the metadata arm cap (a typical histogram chip ≈ 90 candidates)
// while reconstructing every `domain/path/leaf` GCP name. Truly arbitrary
// interleaved separators (`a/b.c/d`) are out of scope — real OTel names
// don't use them.
//
// Output ordering: `s` is always candidates[0]; the rest are sorted
// alphabetically so the emitted coalesce chain is deterministic
// across runs (regenerated golden snapshots stay byte-stable).
//
// Empty input returns `[""]` — callers can detect the "nothing to
// expand" shape via `len(out) == 1`. A name with no rewritable
// underscores (e.g. `job`, `__name__`) returns `[s]` as well; callers
// short-circuit when the slice has a single entry and emit the plain
// MapAccess they always did.
func PromLabelToOTelCandidates(s string) []string {
	if s == "" {
		return []string{""}
	}
	// Prom's synthetic labels (`__name__`, `__address__`,
	// `__metrics_path__`, ...) carry leading `__`. They never originate
	// as OTel-dotted keys, so the function returns them verbatim — no
	// dotted re-expansion.
	if strings.HasPrefix(s, "__") {
		return []string{s}
	}
	// Fast path: lock-free cache hit. Same input label appears across
	// every matcher in every query the gateway serves; computing the
	// powerset once per distinct input is the only call we ever want
	// to make to the slow path below.
	if cached, ok := promLabelCandidateCache.Load(s); ok {
		return cached.([]string)
	}
	out := computePromLabelCandidates(s)
	// LoadOrStore lets concurrent first-encounters race without
	// holding a lock; the loser's slice is discarded by GC. The
	// candidates slice is read-only by contract — callers iterate.
	actual, _ := promLabelCandidateCache.LoadOrStore(s, out)
	return actual.([]string)
}

// computePromLabelCandidates is the cold path that produces the
// powerset of dotted re-expansions for `s`. Factored out of
// [PromLabelToOTelCandidates] so the fast path stays a single
// `sync.Map.Load`. Callers must take the cache miss path; the cache
// itself is managed by [PromLabelToOTelCandidates].
func computePromLabelCandidates(s string) []string {
	// Strip a single leading underscore from the "rewritable" set:
	// Prom's leading-underscore is a grammar marker (`_1invalid` from
	// `1invalid`) and never originated as a dotted segment.
	start := 0
	if start < len(s) && s[start] == '_' {
		start++
	}
	// Collect the indices of every internal underscore — those are the
	// positions we may rewrite to `.`.
	var positions []int
	for i := start; i < len(s); i++ {
		if s[i] == '_' {
			positions = append(positions, i)
		}
	}
	if len(positions) == 0 {
		return []string{s}
	}

	seen := map[string]struct{}{s: {}}
	out := []string{s}
	add := func(b []byte) {
		v := string(b)
		if _, ok := seen[v]; ok {
			return
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}

	if len(positions) > MaxRewritableUnderscores {
		// Fallback: emit `s` + the two uniform expansions (all-dots,
		// all-slashes). The dot powerset and zone enumeration are dropped
		// here to keep the emitter footprint small for pathologically long
		// names; uniform-separator names are the common deep shape.
		for _, sep := range []byte{'.', '/'} {
			b := []byte(s)
			for _, p := range positions {
				b[p] = sep
			}
			add(b)
		}
		return out
	}

	buf := make([]byte, len(s))

	// 1) Dot powerset: every subset of `positions` becomes `.` (the OTel
	// dotted-namespace shape). Bit i of the mask flips positions[i].
	for mask := 1; mask < 1<<len(positions); mask++ {
		copy(buf, s)
		for i, p := range positions {
			if mask&(1<<i) != 0 {
				buf[p] = '.'
			}
		}
		add(buf)
	}

	// 2) Slash zone variants: contiguous DOTS [0,i) → SLASHES [i,j) →
	// UNDERSCORES [j,k), for every split pair 0 ≤ i ≤ j ≤ k. Reconstructs
	// `domain.parts/path/parts/leaf_name` GCP names without the 3^k blowup.
	for i := 0; i <= len(positions); i++ {
		for j := i; j <= len(positions); j++ {
			copy(buf, s)
			for idx, p := range positions {
				switch {
				case idx < i:
					buf[p] = '.'
				case idx < j:
					buf[p] = '/'
				}
			}
			add(buf)
		}
	}

	// Stable order: keep `s` first (so callers that only want the
	// canonical form can read [0]), sort the rest alphabetically.
	if len(out) > 2 {
		sort.Strings(out[1:])
	}
	return out
}

// PromLabelNeedsDottedFallback reports whether `s` has at least one
// candidate dotted expansion — i.e. the underlying CH row might hold
// the key under a dotted form even though the matcher addresses the
// underscored one. The function short-circuits the powerset
// enumeration with a simple "any internal underscore?" check; callers
// in lowering paths use this to gate the coalesce-emit branch so the
// fast path stays a single MapAccess when no rewrite is possible.
func PromLabelNeedsDottedFallback(s string) bool {
	// Prom synthetic labels (`__name__`, `__address__`, ...) are never
	// OTel-dotted; align with the PromLabelToOTelCandidates early-out
	// so the two functions agree on what's "rewritable".
	if strings.HasPrefix(s, "__") {
		return false
	}
	start := 0
	if start < len(s) && s[start] == '_' {
		start++
	}
	for i := start; i < len(s); i++ {
		if s[i] == '_' {
			return true
		}
	}
	return false
}

// OTelToPromLabel returns s rewritten so it satisfies the Prometheus
// label-name grammar `[a-zA-Z_][a-zA-Z0-9_]*`.
//
// Rationale: cerberus stores OTel telemetry verbatim in ClickHouse —
// the per-row Attributes map (Prom metrics) and ResourceAttributes map
// (Loki logs) carry OTel semantic-convention keys like
// `service.name`, `http.request.method`, `network.protocol.version`.
// PromQL's grammar forbids `.` in identifiers, so a `sum by (service.name)`
// panel against cerberus's `/labels` output would silently fail to
// reference any of these keys. Reference Prometheus solves this on the
// receive side (the OTLP-to-Prom translator normalises before storing);
// cerberus translates on the wire-emit side instead so the CH-resident
// data stays OTel-shaped while the wire envelope stays Prom-shaped.
//
// Translation rules (per the OTel-Prometheus interop spec for labels):
//
//  1. Every byte outside `[A-Za-z0-9_]` is replaced with `_`. The Prom
//     label grammar also allows `:` for metric names but NOT for label
//     names — labels are stricter than metric names.
//  2. If the result starts with a digit, a single leading `_` is
//     prepended (`1invalid` → `_1invalid`).
//  3. Empty input returns empty (callers strip empty results separately).
//
// Examples:
//
//	service.name           → service_name
//	http.request.method    → http_request_method
//	network.protocol.name  → network_protocol_name
//	with-dash              → with_dash
//	1invalid               → _1invalid
//	already_ok             → already_ok
//	服务名                  → ___ (multibyte runes are byte-replaced)
//
// The function operates on bytes (not runes) because Prom's grammar is
// ASCII-only: any multibyte UTF-8 sequence is by definition outside
// `[A-Za-z0-9_]` and must be replaced. Byte-level replacement gives one
// `_` per byte of the multibyte rune, which matches the OTel-Prom
// interop spec wording.
func OTelToPromLabel(s string) string {
	if s == "" {
		return ""
	}
	if IsPromLabelName(s) {
		return s
	}
	b := make([]byte, 0, len(s)+1)
	if s[0] >= '0' && s[0] <= '9' {
		b = append(b, '_')
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '_':
			b = append(b, c)
		default:
			b = append(b, '_')
		}
	}
	return string(b)
}

// OTelToPromMetric returns s rewritten so it satisfies the Prometheus
// metric-name grammar `[a-zA-Z_:][a-zA-Z0-9_:]*` — the same rule as
// labels except `:` is allowed. Used for `__name__` projection and
// `/api/v1/metadata` metric keys.
//
// Semantics match OTelToPromLabel except that `:` passes through
// untouched. OTel's own metric-name conventions don't currently use
// `:` (Prom recording rules do), so this is mostly belt-and-braces for
// pre-existing colon-shaped names that flow through cerberus.
func OTelToPromMetric(s string) string {
	if s == "" {
		return ""
	}
	if isPromMetricName(s) {
		return s
	}
	b := make([]byte, 0, len(s)+1)
	if s[0] >= '0' && s[0] <= '9' {
		b = append(b, '_')
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '_', c == ':':
			b = append(b, c)
		default:
			b = append(b, '_')
		}
	}
	return string(b)
}

// IsPromLabelName reports whether s already matches the Prom label-name
// grammar `[a-zA-Z_][a-zA-Z0-9_]*`. Fast-path so already-normalised
// keys pass through without allocation. The `__name__` synthetic label
// matches naturally (double underscores are valid).
func IsPromLabelName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c == '_':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// isPromMetricName reports whether s already matches the Prom metric-name
// grammar `[a-zA-Z_:][a-zA-Z0-9_:]*` (the same as label except `:` is
// allowed).
func isPromMetricName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c == '_', c == ':':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// NormalizeLabelMap rewrites the keys of `in` through OTelToPromLabel
// and returns a fresh map. Values pass through unchanged (Prom values
// are arbitrary strings — only identifiers go through the grammar).
//
// Collision policy: when two source keys normalise to the same target —
// e.g. both `service.name` and `service_name` are present — the
// ALREADY-NORMALISED form wins. The dotted OTel form is the "telemetry
// alias" and the underscored form is the user's intended Prom-style
// identifier; surfacing only the underscored form keeps Grafana panels
// written against `{service_name="x"}` working without double-counting
// the same series. Among colliding rewrites where neither side is
// naturally shaped (`a.b` and `a-b` both → `a_b`), the lexically-first
// source key wins — first writer, never last: the SQL twin of this
// function (internal/api/loki's normalizedLabelsFrag) orders the same way,
// and TestNormalizedLabelsFrag_ChDB_MatchesGoNormalizer holds the two to it.
//
// Implementation: iterate keys in sorted order so the result is
// deterministic regardless of Go's map iteration ordering. For each
// source key K we compute its normalised form N. If N != K (K needed
// rewriting) AND the input already contains N, we drop K — the natural
// form is the authoritative value. Otherwise the (normalised key →
// value) entry lands in the output unless an earlier (lexically smaller)
// source already claimed N.
//
// A nil / empty input returns nil so downstream consumers retain the
// `len(m) == 0` shortcut without an allocation.
func NormalizeLabelMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return in
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, len(in))
	for _, k := range keys {
		n := OTelToPromLabel(k)
		if n == "" {
			continue
		}
		if n != k {
			// k needed rewriting. If the natural form is already in the
			// input, drop k entirely (policy C: underscored form wins).
			if _, ok := in[n]; ok {
				continue
			}
		}
		// First writer wins for non-natural collisions. n == k means
		// `out[n]` was previously unset (sorted iteration visits each
		// natural key exactly once); the `_, exists` guard covers the
		// `a.b` + `a-b` shape so the later one doesn't clobber the
		// earlier.
		if _, exists := out[n]; exists {
			continue
		}
		out[n] = in[k]
	}
	return out
}

// NormalizeLabelNames returns a sorted, de-duplicated slice of label
// names with each entry passed through OTelToPromLabel. Collisions
// follow the same policy as NormalizeLabelMap: a naturally-shaped
// entry wins over a rewrite that would land on it.
//
// Used by the /labels endpoints in both prom + loki, which return a
// flat string slice rather than a label map. nil / empty input returns
// nil so the JSON envelope's `null`-vs-`[]` distinction is left to the
// caller.
func NormalizeLabelNames(in []string) []string {
	if len(in) == 0 {
		return in
	}
	natural := make(map[string]struct{}, len(in))
	for _, s := range in {
		if IsPromLabelName(s) {
			natural[s] = struct{}{}
		}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		n := OTelToPromLabel(s)
		if n == "" {
			continue
		}
		if n != s {
			if _, ok := natural[n]; ok {
				// rewrite would collide with an already-natural form;
				// drop this one.
				continue
			}
		}
		if _, ok := seen[n]; ok {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// WireMetricName returns the `__name__` value the Prometheus surface gives
// the stored metric name s, the one spelling every endpoint advertises it
// under and a `__name__` equality matcher selects it back by:
//
//   - the Prometheus-grammar spelling [OTelToPromMetric] gives it, when the
//     candidate spellings an equality matcher on that spelling reads
//     ([PromLabelToOTelCandidates]) hold s — a name whose only
//     out-of-grammar characters are the `.` and `/` separators the
//     candidates re-expand (`http.server.duration` → `http_server_duration`);
//   - s itself otherwise, as Prometheus advertises a UTF-8 metric name: a
//     name holding a character no candidate re-expands (`métrica_total`,
//     `foo-lat`, `1st_metric`) has no grammar spelling a matcher selects it
//     back by;
//   - for s holding invalid UTF-8, the reading Go gives it, each invalid
//     byte a U+FFFD: the JSON encoder writes that reading on the wire, and a
//     `__name__` matcher on it selects s ([promql] reads a stored name the
//     same way).
func WireMetricName(s string) string {
	if !utf8.ValidString(s) {
		return string([]rune(s))
	}
	escaped := OTelToPromMetric(s)
	if isPromLabelCandidate(escaped, s) {
		return escaped
	}
	return s
}

// MetricNameEqualityCandidates returns the stored metric names a
// `__name__` equality on v selects: the equality candidates of v
// ([PromLabelToOTelCandidates]) that are v itself or that the wire spells
// v ([WireMetricName]), so an equality selects exactly the series named v
// on the wire and the series stored as v. For a Prometheus-grammar v that
// is every candidate, as the wire spells each of them v. For any other v
// it is v alone: every other candidate holds the character no candidate
// re-expands too, so the wire spells it as stored, not v
// (`foo-bar.baz` is advertised as itself, never as `foo-bar_baz`).
func MetricNameEqualityCandidates(v string) []string {
	if !isPromMetricName(v) {
		return []string{v}
	}
	return PromLabelToOTelCandidates(v)
}

// isPromLabelCandidate reports whether s is one of
// PromLabelToOTelCandidates(p), without enumerating the candidates: s is p
// with some of p's rewritable underscores written as `.` or `/`, in a
// pattern the enumeration reaches — any mix of `_` and `.` (the dot
// powerset), or `.`, then `/`, then `_` runs in that order (the separator
// zones), and past MaxRewritableUnderscores the uniform patterns only.
// internal/promql's grammarWireSpelling is its SQL mirror over a stored
// name.
func isPromLabelCandidate(p, s string) bool {
	if p == s {
		return true
	}
	if len(p) != len(s) || p == "" || strings.HasPrefix(p, "__") {
		return false
	}
	start := 0
	if p[0] == '_' {
		start = 1
	}
	const (
		dotZone = iota
		slashZone
		underscoreZone
	)
	rewritable, dots, slashes, underscores := 0, 0, 0, 0
	zone, zoned := dotZone, true
	for i := 0; i < len(p); i++ {
		if i < start || p[i] != '_' {
			if s[i] != p[i] {
				return false
			}
			continue
		}
		rewritable++
		switch s[i] {
		case '.':
			dots++
			zoned = zoned && zone == dotZone
		case '/':
			slashes++
			zoned = zoned && zone != underscoreZone
			zone = max(zone, slashZone)
		case '_':
			underscores++
			zone = underscoreZone
		default:
			return false
		}
	}
	if rewritable > MaxRewritableUnderscores {
		return dots == rewritable || slashes == rewritable || underscores == rewritable
	}
	return slashes == 0 || zoned
}
