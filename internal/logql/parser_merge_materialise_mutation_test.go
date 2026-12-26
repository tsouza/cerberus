package logql

import (
	"context"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestProjectSamples_UnpackReplacesTheLineWithTheUnpackedEntry pins that
// the wire-path Sample reshape projects `| unpack`'s rewritten line
// rather than the raw body column.
//
// Kills the CONDITIONALS_NEGATION on the `err == nil` guarding the
// [PipelineLineExpr] rewrite: negated, the rewrite is discarded on every
// success and callers get the packed JSON payload as the log line, under
// labels that describe its contents.
func TestProjectSamples_UnpackReplacesTheLineWithTheUnpackedEntry(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelLogs()
	l := &Lang{Schema: s}

	plan, meta, err := l.Parse(context.Background(), `{app="api"} | unpack`)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	projected, err := l.ProjectSamples(plan, meta)
	if err != nil {
		t.Fatalf("ProjectSamples: %v", err)
	}
	p, ok := projected.(*chplan.Project)
	if !ok {
		t.Fatalf("ProjectSamples returned %T, want *chplan.Project", projected)
	}

	var line chplan.Expr
	for _, proj := range p.Projections {
		if proj.Alias == LogLineColumn {
			line = proj.Expr
		}
	}
	if line == nil {
		t.Fatalf("no projection aliased %q in %#v", LogLineColumn, p.Projections)
	}
	if ref, ok := line.(*chplan.ColumnRef); ok && ref.Name == s.BodyColumn {
		t.Fatalf("`| unpack` projected the raw %q column as the log line; the unpacked `_entry` member "+
			"is the line, and the body still holds the packed payload", s.BodyColumn)
	}
}
