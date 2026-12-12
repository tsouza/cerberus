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
// The package also admits the tree that grammar builds ([Prepare]): it
// evaluates every duration expression into the field consumers read
// ([EvalDuration]), the one piece of query construction Prometheus's engine
// performs before reading any data, and refuses every construct no consumer
// reads, before the lowering or the migration retention walk reads a field.
package promparse

import "github.com/prometheus/prometheus/promql/parser"

// New returns the PromQL parser cerberus parses every query with, built
// from [Options].
func New() parser.Parser {
	return parser.NewParser(Options())
}

// Options returns the parser options cerberus parses every query with.
//
// EnableExperimentalFunctions is ON. The upstream grammar gates a set of
// functions behind it, and cerberus lowers members of that set, so parsing
// without it would reject queries the engine can answer.
//
// EnableUnquotedUTF8Names is ON, as `promql-unquoted-utf8-names` is on the
// compatibility lane's unquoted-names reference server (its other
// reference runs Prometheus's default flags): a name may hold
// Unicode letters and non-leading dots without quotes, so
// `http.server.duration` is the metric `{__name__="http.server.duration"}`,
// and `foo{service.name="api"}` and `sum by (service.name) (foo)` name the
// label `service.name`. The parser reads the text the client sent, so every
// error position is a position in that text. A grouping or matching label
// holding a colon (`sum by (a:b) (foo)`) is rejected.
// UnquotedUTF8NamesKeywordThenNumber is ON with it: a keyword followed
// directly by a dot and a digit reads as the keyword and a number
// (`1 > bool.5`, `foo offset.5`, `time() atan2.5`), as it does without
// EnableUnquotedUTF8Names. docs/coverage.md § "Unquoted names" lists every
// query these options read differently from a server without them.
//
// EnableBinopFillModifiers is OFF, as it is on the reference server. It
// admits the `fill` binary-operator modifiers, which the lowering has no arm
// for.
//
// The grammar parses the rest of its surface unconditionally, and two parts
// of it build a tree with a field consumers read left at zero or a modifier
// they have no arm for:
//
//   - a duration expression (`[1m+1m]`, `offset (1m*2)`, `offset +(5m)`,
//     `[5m:step()]`) leaves MatrixSelector.Range, a selector's or
//     subquery's OriginalOffset, or SubqueryExpr.Range / Step at zero and
//     stores the expression; [Prepare] evaluates every one into the field
//     before any consumer reads it;
//   - the `anchored` and `smoothed` range-selector modifiers set
//     VectorSelector.Anchored / Smoothed; [Prepare] refuses every query
//     whose answer they change.
func Options() parser.Options {
	return parser.Options{
		EnableExperimentalFunctions:        true,
		EnableUnquotedUTF8Names:            true,
		UnquotedUTF8NamesKeywordThenNumber: true,
	}
}
