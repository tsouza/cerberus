// Package promparse owns the one PromQL parser configuration cerberus parses
// with.
//
// Every non-test construction of a Prometheus parser in this repository —
// outside the vendored upstream snapshots under compatibility/*/upstream/**,
// which are reference code, not cerberus's — goes through [New]. The ten production sites that used to spell the options inline
// — the HTTP handler, both offline explain langs, the migration rule graph and
// the six bench-report harnesses — held one policy in ten statements with
// nothing keeping them in agreement, and the options decide which syntax
// reaches the lowering (see [New]). test/regression's
// TestPromQLParserOptionsHaveASingleSource fails on any non-test file that
// constructs a parser directly, so an eleventh site cannot quietly choose
// different options.
//
// The package also evaluates the duration expressions that grammar parses
// ([EvalDuration]), the one piece of query construction Prometheus's engine
// performs before reading any data that every PromQL entry point needs.
package promparse

import "github.com/prometheus/prometheus/promql/parser"

// New returns the PromQL parser cerberus parses every query with.
//
// EnableExperimentalFunctions is ON. The upstream grammar gates a set of
// functions behind it, and cerberus lowers members of that set, so parsing
// without it would reject queries the engine can answer.
//
// EnableBinopFillModifiers and EnableUnquotedUTF8Names are OFF, as they are
// on the reference server the compatibility lanes grade against.
// EnableBinopFillModifiers admits the `fill` binary-operator modifiers,
// which the lowering has no arm for. EnableUnquotedUTF8Names admits
// unquoted Unicode letters and dots in names.
//
// The grammar parses the rest of its surface unconditionally, and two parts
// of it reach the lowering with a field it reads left at zero or a modifier
// it has no arm for:
//
//   - a duration expression (`[1m+1m]`, `offset (1m*2)`, `[5m:step()]`)
//     leaves MatrixSelector.Range, a selector's or subquery's
//     OriginalOffset, or SubqueryExpr.Range / Step at zero and stores the
//     expression; internal/promql's preprocessQuery evaluates every one
//     with [EvalDuration] before anything reads the field;
//   - the `anchored` and `smoothed` range-selector modifiers set
//     VectorSelector.Anchored / Smoothed; preprocessQuery rejects every
//     query whose answer they change.
func New() parser.Parser {
	return parser.NewParser(parser.Options{EnableExperimentalFunctions: true})
}
