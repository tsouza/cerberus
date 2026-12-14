package prom

import (
	"fmt"
	"slices"

	"github.com/prometheus/prometheus/util/annotations"

	"github.com/tsouza/cerberus/internal/engine"
)

// maxWireAnnotations is how many warnings, and separately how many infos,
// the reference HTTP API returns before folding the rest into one line
// counting them (web/api/v1 respond).
const maxWireAnnotations = 10

// wireAnnotations are a successful answer's annotations as the reference
// HTTP API writes them: each one's text followed by the position, in the
// query text, of the expression that raised it.
type wireAnnotations struct {
	warnings, infos []string
}

// newWireAnnotations renders held, the annotations the engine found hold
// for query's answer, the way the reference does (util/annotations): two
// annotations with the same text are one, keeping the position of the one
// raised last, and each kind past [maxWireAnnotations] is folded into one
// line counting the rest. The reference keeps its annotations in a map, so
// the order on its wire, and which ones a fold keeps, is not defined;
// here each list is sorted and a fold keeps the first ones.
func newWireAnnotations(query string, held []engine.Annotation) wireAnnotations {
	var set annotations.Annotations
	for _, a := range held {
		set.Add(a.Err)
	}
	warnings, infos := set.AsStrings(query, 0, 0)
	return wireAnnotations{
		warnings: foldAnnotationLines(warnings, "warning"),
		infos:    foldAnnotationLines(infos, "info"),
	}
}

// foldAnnotationLines sorts lines and keeps the first [maxWireAnnotations],
// followed by the reference's line counting the ones it leaves out.
func foldAnnotationLines(lines []string, kind string) []string {
	slices.Sort(lines)
	if len(lines) <= maxWireAnnotations {
		return lines
	}
	return append(lines[:maxWireAnnotations:maxWireAnnotations], fmt.Sprintf("%d more %s annotations omitted", len(lines)-maxWireAnnotations, kind))
}

// success returns the success envelope for data carrying a's annotations.
func (a wireAnnotations) success(data any) Response {
	return Response{Status: "success", Data: data, Warnings: a.warnings, Infos: a.infos}
}
