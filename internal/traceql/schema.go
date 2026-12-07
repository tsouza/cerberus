package traceql

import (
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// SpanScan is a Scan of s's spans table declaring the roles of its id and
// timestamp columns, which the plan's consumers — the trace-lookup joins, the
// emit-time spans-scan bound guard — read the columns off.
func SpanScan(s schema.Traces) *chplan.Scan {
	return &chplan.Scan{Table: s.SpansTable, Roles: []chplan.Column{
		{Name: s.TraceIDColumn, Role: chplan.RoleTraceID},
		{Name: s.SpanIDColumn, Role: chplan.RoleSpanID},
		{Name: s.ParentSpanIDColumn, Role: chplan.RoleParentSpanID},
		{Name: s.TimestampColumn, Role: chplan.RoleTimestamp},
	}}
}

func nestedSetAnnotate(input chplan.Node, s schema.Traces) *chplan.NestedSetAnnotate {
	return &chplan.NestedSetAnnotate{
		Input:              input,
		SpansTable:         s.SpansTable,
		TraceIDColumn:      s.TraceIDColumn,
		SpanIDColumn:       s.SpanIDColumn,
		ParentSpanIDColumn: s.ParentSpanIDColumn,
		TimestampColumn:    s.TimestampColumn,
	}
}
