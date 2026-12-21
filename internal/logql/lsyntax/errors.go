package lsyntax

import (
	"errors"
	"fmt"
)

// ErrParse is the sentinel every parse failure wraps, so callers can
// branch on errors.Is(err, ErrParse). Its text is Loki's ErrParse text.
var ErrParse = errors.New("failed to parse the log query")

// ParseError is returned when a query fails to parse. Its message is the
// one Loki's parser returns for the same query, word for word:
//
//   - a syntax error reads `syntax error: unexpected X[, expecting Y]`, at
//     the line and column Loki's parser reports;
//   - an error Loki's scanner raises on a token (a malformed number,
//     string, range or character) carries the scanner's text, at the
//     scanner's line and column;
//   - an error raised as a construct is built or validated (an invalid
//     regular expression, a grouping a function does not allow, the
//     empty-compatible matcher rule) carries no position, as Loki's does.
//
// The agpl_oracle build pins this against Loki's own parser over a
// generated corpus of malformed queries (parse_error_agpl_test.go).
type ParseError struct {
	msg       string
	line, col int
}

// Error renders the message as Loki renders it: prefixed with its position
// when it has one, and with `parse error : ` when it has none. A zero line
// with a column is a position: Loki's scanner reports a zero line for a
// token it read past.
func (p ParseError) Error() string {
	if p.line != 0 || p.col != 0 {
		return fmt.Sprintf("parse error at line %d, col %d: %s", p.line, p.col, p.msg)
	}
	return "parse error : " + p.msg
}

// Is lets errors.Is(err, ErrParse) match any ParseError.
func (p ParseError) Is(target error) bool { return target == ErrParse }

// NewParseError builds a ParseError at the given source position. A zero
// line and column render without the positional prefix.
func NewParseError(msg string, line, col int) ParseError {
	return ParseError{msg: msg, line: line, col: col}
}
