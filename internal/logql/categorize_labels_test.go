package logql_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/logql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestLogQueryCategorizeLabelsMovesDetectedLevelToMetadata pins where a log
// query projects the synthesized detected_level. Reference Loki stores it as
// structured metadata, so a categorize-labels response keys the stream on the
// indexed labels alone and carries the level in each entry's metadata, over
// the LogAttributes map when the schema has one and on its own when it does
// not. Without the flag the level stays in the stream identity, beside the
// unchanged LogAttributes metadata.
func TestLogQueryCategorizeLabelsMovesDetectedLevelToMetadata(t *testing.T) {
	t.Parallel()

	const (
		indexedLevel   = "mapConcat(`ResourceAttributes`, mapFilter((k, v) -> (v != ?), map(?, `_logql_detected_level`))) AS `Attributes`"
		indexedOnly    = "`ResourceAttributes` AS `Attributes`"
		indexedMatched = "mapUpdate(`ResourceAttributes`, mapFilter((k, v) -> (v != ?), map(?, ?))) AS `Attributes`"
		plainMetadata  = "toJSONString(mapFilter((k, v) -> (v != ?), `LogAttributes`)) AS `Metadata`"
		mergedMetadata = "toJSONString(mapFilter((k, v) -> (v != ?), mapUpdate(`LogAttributes`, map(?, `_logql_detected_level`)))) AS `Metadata`"
		levelMetadata  = "toJSONString(mapFilter((k, v) -> (v != ?), map(?, `_logql_detected_level`))) AS `Metadata`"
	)
	withAttributes := schema.DefaultOTelLogs()
	withoutAttributes := schema.DefaultOTelLogs()
	withoutAttributes.AttributesColumn = ""

	for _, tc := range []struct {
		name       string
		query      string
		schema     schema.Logs
		categorize bool
		want       []string
	}{
		{"plain", `{job="api"}`, withAttributes, false, []string{indexedLevel, plainMetadata}},
		{"categorized", `{job="api"}`, withAttributes, true, []string{indexedOnly, mergedMetadata}},
		{"categorized, a label matched through a column", `{service_name="api"}`, withAttributes, true, []string{indexedMatched, mergedMetadata}},
		{"plain without LogAttributes", `{job="api"}`, withoutAttributes, false, []string{indexedLevel}},
		{"categorized without LogAttributes", `{job="api"}`, withoutAttributes, true, []string{indexedOnly, levelMetadata}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			start := time.Date(2026, 5, 11, 0, 0, 0, 0, time.UTC)
			l := &logql.Lang{
				Schema: tc.schema, Start: start, End: start.Add(time.Hour),
				LogLineLimit: 100, LogLineBackward: true, CategorizeLabels: tc.categorize,
			}
			dr, err := (&engine.Engine{Optimizer: optimizer.Default()}).DryRunSQL(context.Background(), l, tc.query)
			if err != nil {
				t.Fatalf("DryRunSQL: %v", err)
			}
			outer, _, _ := strings.Cut(dr.SQL, " FROM ")
			for _, projection := range tc.want {
				if !strings.Contains(outer, projection) {
					t.Errorf("outer SELECT lacks %s:\n%s", projection, outer)
				}
			}
			if tc.schema.AttributesColumn == "" && !tc.categorize && strings.Contains(outer, "AS `Metadata`") {
				t.Errorf("outer SELECT projects Metadata on a schema without LogAttributes:\n%s", outer)
			}
		})
	}
}
