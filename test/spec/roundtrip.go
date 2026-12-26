// Package spec — round-trip extension.
//
// This file defines the (optional) `seed:` / `expected_rows:` section
// contract that TXTAR fixtures can use to opt into a semantic
// assertion layer on top of today's text-equality `sql:` golden.
//
// When BOTH sections are present, the `chdb` build-tagged runner
// (see runner_chdb.go) opens an in-process chDB session, applies the
// `seed:` DDL+INSERTs, executes the emitted `sql:` after binding the
// `args:` placeholders, and asserts the resulting rows match
// `expected_rows:`. Without the `chdb` build tag the sections are
// ignored — fixtures still parse cleanly.
//
// Section contract:
//
//   - `seed:` — one or more semicolon-terminated CH statements (DDL +
//     INSERTs) that populate the session. Authors should include
//     deterministic ORDER BY-able data; the runner does not sort
//     rows on its own.
//
//   - `expected_rows:` — JSON array of arrays. Each inner array is one
//     row, with values positionally matching the SELECT projection of
//     the emitted `sql:`. Map(String,String) columns appear as JSON
//     objects ({"job":"api"}) — the runner round-trips Map columns
//     through `toJSONString(...)` server-side and decodes them on the
//     Go side (per the chDB driver probe, native Map scan panics in
//     parquet-go inside chdb-go v1.11.0).
//
//   - `raw_strings:` (optional, presence-only) — disables the runner's
//     heuristic JSON-decoding of String/[]byte cells. Without it, any
//     cell whose string content starts with `{` or `[` is decoded
//     into a map/slice value before comparison, and expected_rows
//     must mirror the decoded shape. With it, the runner returns the
//     raw string, and expected_rows asserts the literal payload — the
//     correct mode for fixtures that exercise JSON pass-through (e.g.
//     `| json`/`| logfmt` on log lines that contain brace-prefixed
//     content).
//
// We chose JSON over TSV for `expected_rows:` because Map columns
// embed nested structure that TSV cannot represent without an
// escaping convention, and because reflect.DeepEqual on the decoded
// shape (slice of map[string]any) handles map-key ordering for free.
package spec

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// RoundTripSections is the parsed shape of the optional `seed:` /
// `expected_rows:` / `sql:` / `args:` sections attached to a fixture.
//
// When `Seed` is empty or `expected_rows:` is missing, the fixture
// has not opted into round-trip execution. Callers should check
// IsRoundTrip(). An explicit empty array (`[]`) IS a valid opt-in
// — it asserts the predicate filters all rows out, which is the
// only way to make post-aggregation predicate boundaries (e.g.
// `| count() > 0` against zero matching rows) discriminating in the
// round-trip layer.
type RoundTripSections struct {
	// Seed is the CH DDL+INSERT script that populates the in-process
	// chDB session. The runner splits on semicolons and runs each
	// statement individually so chdb-go's single-statement Exec
	// works.
	Seed string

	// ExpectedRows is the parsed JSON content of `expected_rows:`.
	// Each row is a slice of `any` mirroring the emitted SQL's
	// SELECT projection. Map columns are unmarshalled as
	// map[string]any. Stays nil when the section is absent; becomes
	// `[][]any{}` (non-nil, len 0) when the section is `[]`.
	ExpectedRows [][]any

	// SQL is the raw `sql:` section (after normalization). The
	// runner rewrites Map column references to wrap them in
	// `toJSONString(...)` before binding args.
	SQL string

	// Args is the bound []any matching the `?` placeholders in SQL,
	// parsed from the `args:` text format the emitter writes.
	Args []any

	// RawStrings disables the runner's heuristic JSON-decoding of
	// String/[]byte cells (decodeString in runner_chdb.go promotes
	// `{...}`/`[...]`-prefixed strings to map/slice values). Opt in
	// when a fixture asserts a literal brace-prefixed payload — its
	// expected_rows would otherwise have to mirror the decoded shape
	// and lose round-trip fidelity with the actual SQL output. Set
	// by the presence of the `raw_strings:` section in the fixture.
	RawStrings bool

	// expectedRowsPresent records whether the fixture authored an
	// `expected_rows:` section at all (even an empty `[]`), so
	// IsRoundTrip can distinguish "no opt-in" from "opt-in,
	// asserts zero rows".
	expectedRowsPresent bool
}

// RoundTripResult is the opaque handoff from [RunRoundTripSQL] to
// [RunParity]. A successful post-optimizer round trip proves two facts parity
// otherwise used to rediscover expensively: this fixture's isolated database
// has already been seeded, and the driver has already reported the result
// projection's column names. Its fields stay private so callers can only pass
// the result through; they cannot fabricate a weaker parity input.
type RoundTripResult struct {
	fixtureName       string
	projectionColumns []string
	// tableColumns is the fixture DDL catalog, independent of query output.
	// It binds wildcard leaves when checking schemas against minimal seeds.
	tableColumns map[string][]string
	// cells are the result rows as the driver returned them, before
	// [DecodeCell]: a log line is compared by its text, which decoding a
	// JSON line loses.
	cells  [][]any
	seeded bool
}

// IsRoundTrip reports whether the fixture opted into the
// seed+expected_rows assertion path. An explicit `expected_rows: []`
// counts as opt-in.
func (r *RoundTripSections) IsRoundTrip() bool {
	return strings.TrimSpace(r.Seed) != "" && r.expectedRowsPresent
}

// LoadRoundTrip extracts `seed:` / `expected_rows:` / `sql:` / `args:`
// from a fixture. Missing sections produce an empty/false result;
// invalid JSON or args returns an error.
func LoadRoundTrip(c *Case) (*RoundTripSections, error) {
	out := &RoundTripSections{}

	if v, ok := c.Section("seed"); ok {
		out.Seed = v
	}
	if v, ok := c.Section("expected_rows"); ok {
		v = strings.TrimSpace(v)
		if v != "" {
			out.expectedRowsPresent = true
			if err := json.Unmarshal([]byte(v), &out.ExpectedRows); err != nil {
				return nil, fmt.Errorf("expected_rows JSON: %w", err)
			}
			if out.ExpectedRows == nil {
				// `[]` unmarshals to a nil slice in some Go
				// versions; normalize to non-nil empty slice so
				// reflect.DeepEqual against the runner's empty
				// `got` slice succeeds.
				out.ExpectedRows = [][]any{}
			}
		}
	}
	if v, ok := c.Section("sql"); ok {
		out.SQL = strings.TrimSpace(v)
	}
	if v, ok := c.Section("args"); ok {
		args, err := parseArgs(v)
		if err != nil {
			return nil, fmt.Errorf("args: %w", err)
		}
		out.Args = args
	}
	if _, ok := c.Section("raw_strings"); ok {
		out.RawStrings = true
	}
	return out, nil
}

// argsLineRe matches one line of the args section, e.g.:
//
//	[0] string = "temperature"
//	[1] float64 = 100
//	[2] int64 = 9
//
// The format is what chsql_test.formatArgs writes via fmt.Fprintf
// with the verb `%T = %#v`. Re-parsing it back to a []any covers the
// three numeric kinds (int64, float64) plus strings; that matches
// every fixture we ship today.
var argsLineRe = regexp.MustCompile(`^\[(\d+)\]\s+(\S+)\s*=\s*(.*)$`)

func parseArgs(s string) ([]any, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "(none)" {
		return nil, nil
	}
	lines := strings.Split(s, "\n")
	args := make([]any, 0, len(lines))
	for _, raw := range lines {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		m := argsLineRe.FindStringSubmatch(raw)
		if m == nil {
			return nil, fmt.Errorf("malformed args line %q", raw)
		}
		idx, _ := strconv.Atoi(m[1])
		if idx != len(args) {
			return nil, fmt.Errorf("args line %q out of sequence (want index %d)", raw, len(args))
		}
		typ := m[2]
		val := strings.TrimSpace(m[3])
		v, err := parseArgValue(typ, val)
		if err != nil {
			return nil, fmt.Errorf("args[%d] (%s): %w", idx, typ, err)
		}
		args = append(args, v)
	}
	return args, nil
}

// parseArgValue decodes one Go literal as produced by `%#v`. It only
// needs to handle the types the emitter currently produces.
func parseArgValue(typ, raw string) (any, error) {
	switch typ {
	case "string":
		// %#v wraps strings in double quotes; strconv.Unquote
		// undoes it (handling embedded escapes).
		return strconv.Unquote(raw)
	case "int", "int64":
		return strconv.ParseInt(raw, 10, 64)
	case "uint", "uint64":
		return strconv.ParseUint(raw, 10, 64)
	case "float64":
		return strconv.ParseFloat(raw, 64)
	case "bool":
		return strconv.ParseBool(raw)
	default:
		return nil, fmt.Errorf("unsupported type %q", typ)
	}
}
