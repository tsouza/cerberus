package surfaceparity

import (
	"testing"

	promparser "github.com/prometheus/prometheus/promql/parser"
)

// TestPromBinaryOpsCoverParser pins that the ledger probes every binary
// operator the pinned parser produces: an operator token that parses
// between two vectors must have a probe, so a parser bump that adds one
// cannot leave it out of the coverage ledger unseen.
func TestPromBinaryOpsCoverParser(t *testing.T) {
	p := promparser.NewParser(promparser.Options{})
	probed := map[promparser.ItemType]bool{}
	for _, b := range promBinaryOps {
		expr, err := p.ParseExpr(b.probe)
		if err != nil {
			t.Fatalf("probe %q for %s does not parse: %v", b.probe, b.sym, err)
		}
		bin, ok := expr.(*promparser.BinaryExpr)
		if !ok {
			t.Fatalf("probe %q for %s parses as %T, want a binary expression", b.probe, b.sym, expr)
		}
		probed[bin.Op] = true
	}
	for item, text := range promparser.ItemTypeStr {
		if !item.IsOperator() {
			continue
		}
		expr, err := p.ParseExpr("a " + text + " b")
		if err != nil {
			continue
		}
		if bin, ok := expr.(*promparser.BinaryExpr); ok && bin.Op == item && !probed[item] {
			t.Errorf("binary operator %q has no probe in promBinaryOps", text)
		}
	}
}
