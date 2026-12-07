//go:build chdb

package tempo_test

import "github.com/tsouza/cerberus/internal/schema"

// linklessTraces is the default traces schema for a fixture table that
// declares no Links column: the schema names no links column, so no
// statement reads one, as for any schema that leaves the optional links
// column unset.
func linklessTraces() schema.Traces {
	s := schema.DefaultOTelTraces()
	s.LinksColumn = ""
	return s
}

// bareTraces is linklessTraces for a fixture table that declares no
// ServiceName column either: the schema names no dedicated service.name
// column, so a statement reads the service from ResourceAttributes.
func bareTraces() schema.Traces {
	s := linklessTraces()
	s.ServiceNameColumn = ""
	return s
}
