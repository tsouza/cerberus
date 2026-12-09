package ast

import (
	"strings"
	"testing"
)

// attributeChainOperands is the number of attributes in attributeChain.
const attributeChainOperands = 20_001

// maxAttributeChainAlloc bounds what lexing attributeChain, and what
// parsing it, may allocate: its tokens, and for the parse its tree and
// identifiers, about 5.5 and 6.5 MiB. With a lookahead that copied the
// scanner, 1 KiB read buffer and all, onto the heap, lexing it allocated
// 33 MB.
const maxAttributeChainAlloc = 8_000_000

// attributeChain is a `||` chain of attributeChainOperands attributes, 120 KB.
func attributeChain() string {
	return "{ .a" + strings.Repeat(" || .a", attributeChainOperands-1) + " }"
}

// TestLexingAttributesCopiesNoScanner pins that the lexer looks ahead past
// an attribute's scope without copying its scanner, lexing and parsing.
// Not parallel: the allocation count is process-wide.
func TestLexingAttributesCopiesNoScanner(t *testing.T) {
	q := attributeChain()
	for name, f := range map[string]func() error{
		"tokenize":  func() error { _, err := tokenize(q); return err },
		"parseTree": func() error { _, err := parseTree(q); return err },
	} {
		alloc, err := allocatedBy(f)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if alloc > maxAttributeChainAlloc {
			t.Errorf("%s of %d attributes allocated %d bytes; want at most %d", name, attributeChainOperands, alloc, maxAttributeChainAlloc)
		}
	}
}
