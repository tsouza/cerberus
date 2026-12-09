package traceql

import (
	"strings"

	"github.com/tsouza/cerberus/internal/chplan"
)

// Undecorated returns the plan of a search's matching spans: plan without
// the Project decorateSpans adds for the /api/search envelope (and the
// spanset aggregates' lookups it joins in), or plan itself when it carries
// none. Tests that pin which spans a search matches read it.
func Undecorated(plan chplan.Node) chplan.Node {
	p, ok := plan.(*chplan.Project)
	if !ok || !isEnvelopeProjection(p) {
		return plan
	}
	if l, ok := p.Input.(*chplan.TraceLookupFilter); ok && l.ExposeLookups {
		return l.Input
	}
	return p.Input
}

func isEnvelopeProjection(p *chplan.Project) bool {
	for _, pr := range p.Projections {
		if pr.Alias == SpanNameAlias || strings.HasPrefix(pr.Alias, SpanAttributeAliasPrefix) ||
			strings.HasPrefix(pr.Alias, SpanAttributeMapAliasPrefix) ||
			strings.HasPrefix(pr.Alias, SpansetAttributeAliasPrefix) {
			return true
		}
	}
	return false
}

// MaxInlineArithmeticOperators is maxInlineArithmeticOperators, the longest
// integer arithmetic lowered with its operands repeated at each operation.
const MaxInlineArithmeticOperators = maxInlineArithmeticOperators

// MaxRegionedArithmeticOperations is maxRegionedArithmeticOperations, the
// longest float chain lowered in regions of nested operations.
const MaxRegionedArithmeticOperations = maxRegionedArithmeticOperations
