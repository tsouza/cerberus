package ast

import "testing"

func TestParseLenientRemovesIncompleteMatchers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ query, want string }{
		// A filter left with its attribute alone becomes `true`.
		{`{ resource.cluster = }`, `{ true }`},
		// Elsewhere the attribute stays, bare.
		{`{ span.http.method = "GET" && resource.cluster = }`, "{ (span.http.method = `GET`) && resource.cluster }"},
		{`{ span.partial = || resource.cluster = }`, `{ span.partial || resource.cluster }`},
		{`{ span.a = } && { span.b = "x" }`, "{ true } && { span.b = `x` }"},
		// A query that parses keeps every comparison as written: the
		// lenient parse applies none of Parse's rewrites.
		{`{ span.a = "x" || span.a = "y" }`, "{ (span.a = `x`) || (span.a = `y`) }"},
	} {
		if _, err := Parse(tc.query); err == nil && tc.query != `{ span.a = "x" || span.a = "y" }` {
			t.Fatalf("strict Parse(%q) succeeded; autocomplete leniency leaked into the language parser", tc.query)
		}
		expr, err := ParseLenient(tc.query)
		if err != nil {
			t.Fatalf("ParseLenient(%q): %v", tc.query, err)
		}
		if got := expr.String(); got != tc.want {
			t.Errorf("ParseLenient(%q) = %s, want %s", tc.query, got, tc.want)
		}
	}
}

func TestParseLenientKeepsUnrelatedSyntaxErrors(t *testing.T) {
	t.Parallel()
	if _, err := ParseLenient("{{{"); err == nil {
		t.Fatal("ParseLenient accepted an unrelated malformed query")
	}
}

func TestRemoveIncompleteMatchersRequiresOperandAndRightBoundary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		tokens      []token
		wantChanged bool
		wantKinds   []tokenKind
	}{
		{
			name:      "comparison cannot be its own operand",
			tokens:    []token{{kind: tokOpenBrace}, {kind: tokEq}, {kind: tokCloseBrace}},
			wantKinds: []tokenKind{tokOpenBrace, tokEq, tokCloseBrace},
		},
		{
			name:      "right operand is not incomplete",
			tokens:    []token{{kind: tokName}, {kind: tokEq}, {kind: tokInteger}},
			wantKinds: []tokenKind{tokName, tokEq, tokInteger},
		},
		{
			name:      "trailing comparison has no boundary token",
			tokens:    []token{{kind: tokName}, {kind: tokEq}},
			wantKinds: []tokenKind{tokName, tokEq},
		},
		{
			name:        "operand may start the token slice",
			tokens:      []token{{kind: tokName}, {kind: tokEq}, {kind: tokCloseBrace}},
			wantChanged: true,
			wantKinds:   []tokenKind{tokName, tokCloseBrace},
		},
		{
			// `{ = && .x = }`: the first `=` has no left operand and stays;
			// the second one has, and goes.
			name:        "a comparison with no left operand is skipped, not the end of the scan",
			tokens:      []token{{kind: tokOpenBrace}, {kind: tokEq}, {kind: tokAnd}, {kind: tokName}, {kind: tokEq}, {kind: tokCloseBrace}},
			wantChanged: true,
			wantKinds:   []tokenKind{tokOpenBrace, tokEq, tokAnd, tokName, tokCloseBrace},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, changed := removeIncompleteMatchers(tc.tokens)
			if changed != tc.wantChanged {
				t.Fatalf("removeIncompleteMatchers changed = %v, want %v", changed, tc.wantChanged)
			}
			if len(got) != len(tc.wantKinds) {
				t.Fatalf("removeIncompleteMatchers returned %d tokens, want %d: %+v", len(got), len(tc.wantKinds), got)
			}
			for i, want := range tc.wantKinds {
				if got[i].kind != want {
					t.Fatalf("removeIncompleteMatchers token %d = %v, want %v", i, got[i].kind, want)
				}
			}
		})
	}
}

// NOT KILLABLE — documented, not defended by a test.
//
// parse.go:`root == nil || len(root.Pipeline.Elements) == 0`
// (INVERT_LOGICAL, `||` -> `&&`). Both operands are always false
// together, so neither form ever enters the branch. parseTokens returns a nil
// root only alongside a non-nil error, which loneAttribute has already
// returned on; on the success path parseRoot returns the result of
// newRootExpr, newRootExprWithMetrics or newRootExprWithMetricsTwoStage,
// each of which is non-nil and sets Pipeline through asPipeline. asPipeline
// either wraps a bare element in a one-element Pipeline or passes through a
// Pipeline built from a slice seeded with a parsed first stage — non-empty in
// both cases, and inductively so for nested parenthesised pipelines. The
// guard is a post-condition check on that internal contract.
