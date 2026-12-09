package ast

import (
	"strconv"
	"strings"
	"testing"
)

// TestCleanLenient pins the token stream the lenient cleanup produces, case
// by case for each of its rules, independently of whether the cleaned query
// then parses.
func TestCleanLenient(t *testing.T) {
	t.Parallel()

	for _, tc := range cleanLenientCases {
		toks, err := tokenize(tc.query)
		if err != nil {
			t.Fatalf("tokenize(%q): %v", tc.query, err)
		}
		cleaned, ok := cleanLenient(toks)
		if !ok {
			t.Fatalf("cleanLenient(%q) left nothing", tc.query)
		}
		if got := renderTokens(cleaned); got != tc.want {
			t.Errorf("cleanLenient(%q) = %s, want %s", tc.query, got, tc.want)
		}
	}
}

// cleanLenientCases are the queries TestCleanLenient cleans, each with the
// token stream it cleans to.
var cleanLenientCases = []struct{ query, want string }{
	// The operator of a matcher with no value goes; a complete matcher
	// stays.
	{`{ .a = }`, `{ .a }`},
	{`{ .a = 1 }`, `{ .a = 1 }`},
	{`{ span.a = && .b = 1 }`, `{ span.a && .b = 1 }`},
	{`{ resource.a = }`, `{ resource.a }`},
	{`{ parent.span.a = && .b = 1 }`, `{ parent.span.a && .b = 1 }`},
	{`{ parent.resource.a = }`, `{ parent.resource.a }`},
	{`{ parent.a = }`, `{ parent.a }`},
	{`{ name = }`, `{ name }`},
	{`{ 1 = .a }`, `{ 1 = .a }`},
	// A connector with no operand on one side goes: at either end, next to
	// a brace or a parenthesis, or next to another connector.
	{`&& { .a = 1 }`, `{ .a = 1 }`},
	{`{ .a = 1 } &&`, `{ .a = 1 }`},
	{`{ && .a = 1 }`, `{ .a = 1 }`},
	{`{ .a = 1 && }`, `{ .a = 1 }`},
	{`{ ( && .a = 1 ) }`, `{ ( .a = 1 ) }`},
	{`{ ( .a = 1 || ) }`, `{ ( .a = 1 ) }`},
	{`{ .a = 1 && && .b = 1 }`, `{ .a = 1 && .b = 1 }`},
	{`{ .a = 1 || && .b = 1 }`, `{ .a = 1 && .b = 1 }`},
	{`{ .a = 1 } && { .b = 1 }`, `{ .a = 1 } && { .b = 1 }`},
	{`1 && 2`, `1 && 2`},
	// Parentheses whose contents all went, nested or not, go too.
	{`{ ( && ) && .a = 1 }`, `{ .a = 1 }`},
	{`{ ( ( || ) ) || .a = 1 }`, `{ .a = 1 }`},
	{`{ ( .a = ) }`, `{ ( .a ) }`},
	{`{ ( .a = 1 ) && ( || ) }`, `{ ( .a = 1 ) }`},
	{`{ ( .a = 1 && }`, `{ ( .a = 1 }`},
	// Unclosed braces are closed.
	{`{ .a = 1`, `{ .a = 1 }`},
	{`{ .a = 1 } && { .b =`, `{ .a = 1 } && { .b }`},
	// Only the tokens before the first pipe are cleaned.
	{`{ .a = } | { .b = } | count() > 1`, `{ .a } | { .b = } | count ( ) > 1`},
	{`{ .a = 1 && } | count() > 1`, `{ .a = 1 } | count ( ) > 1`},
}

// TestCleanLenientLeavesNothing pins that a query whose every token goes
// reports nothing to parse.
func TestCleanLenientLeavesNothing(t *testing.T) {
	t.Parallel()
	for _, q := range []string{`&&`, `|| &&`} {
		toks, err := tokenize(q)
		if err != nil {
			t.Fatalf("tokenize(%q): %v", q, err)
		}
		if cleaned, ok := cleanLenient(toks); ok {
			t.Errorf("cleanLenient(%q) = %s, want nothing left", q, renderTokens(cleaned))
		}
	}
}

// renderTokens spells toks back as query text, one space between tokens and
// none inside an attribute, leaving out the end-of-attribute markers.
func renderTokens(toks []token) string {
	spell := map[tokenKind]string{
		tokOpenBrace: "{", tokCloseBrace: "}", tokOpenParen: "(", tokCloseParen: ")", tokPipe: "|",
		tokAnd: "&&", tokOr: "||", tokEq: "=", tokGt: ">", tokCount: "count", tokName: "name",
		tokDot: ".", tokSpanDot: "span.", tokResourceDot: "resource.", tokParentDot: "parent.",
	}
	var out []string
	glue := false
	for _, tk := range toks {
		var word string
		switch tk.kind {
		case tokEOF, tokEndAttribute:
			continue
		case tokIdentifier:
			word = tk.str
		case tokInteger:
			word = strconv.Itoa(tk.integer())
		default:
			word = spell[tk.kind]
		}
		if glue {
			out[len(out)-1] += word
		} else {
			out = append(out, word)
		}
		glue = strings.HasSuffix(word, ".") && tk.kind != tokIdentifier
	}
	return strings.Join(out, " ")
}

// TestAttributeUnscoped pins which attributes read the span and the resource
// attributes alike.
func TestAttributeUnscoped(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		attr Attribute
		want bool
	}{
		{NewScopedAttribute(AttributeScopeNone, false, "a"), true},
		{NewScopedAttribute(AttributeScopeSpan, false, "a"), false},
		{NewScopedAttribute(AttributeScopeResource, false, "a"), false},
		{NewIntrinsic(IntrinsicName), false},
	} {
		if got := tc.attr.Unscoped(); got != tc.want {
			t.Errorf("%s.Unscoped() = %v, want %v", tc.attr, got, tc.want)
		}
	}
}
