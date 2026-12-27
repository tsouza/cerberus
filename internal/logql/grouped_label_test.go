package logql

import (
	"strings"
	"testing"
)

// TestGroupedLabelIsEmptyWhereAStageDeletedIt pins where `sum by (env)`
// groups a row as empty although its pipeline ends with an env: on a row
// without an error from which a stage deleted env before a later one wrote
// it. deleted is that deletion's condition, "" where the grouping tests none
// because no stage deleted env or none can have written it since.
func TestGroupedLabelIsEmptyWhereAStageDeletedIt(t *testing.T) {
	t.Parallel()
	const (
		value   = "if(mapContains(`LogAttributes`, 'env'), `LogAttributes`['env'], `ResourceAttributes`['env'])"
		present = "((" + value + " != '') OR mapContains(`LogAttributes`, 'env'))"
		isA     = "(" + value + " = 'a')"
		noError = "if((not(mapContains(`_logql_labels_1`, '__error__')) AND "
	)
	for stages, deleted := range map[string]string{
		`| drop env | label_format env="z"`:             present,
		`| drop tenant, env | label_format env="z"`:     present,
		`| drop env="a" | label_format env="z"`:         isA,
		`| drop tenant | label_format env="z"`:          "",
		`| drop env | label_format tenant="z"`:          "",
		`| keep tenant | label_format env="z"`:          present,
		`| keep env="a" | label_format env="z"`:         "(" + present + " AND not(" + isA + "))",
		`| keep env | label_format env="z"`:             "",
		`| label_format x=env | label_format env="z"`:   present,
		`| label_format x=tenant | label_format env=""`: "",
		`| drop env | label_format env=tenant`:          present,
		`| drop env | label_format x=tenant`:            "",
		`| drop env | json`:                             present,
	} {
		t.Run(stages, func(t *testing.T) {
			t.Parallel()
			got := seriesIdentitySQL(t, `count_over_time({app="api"} `+stages+` [5m])`, lowerCtx{OuterByLabels: []string{"env"}, groupsSamples: true})
			if deleted == "" {
				if strings.Contains(got, "'__error__')) AND ") {
					t.Errorf("the identity %s tests a deletion of env", got)
				}
				return
			}
			if want := "'env', " + noError + deleted + "), '', if("; !strings.Contains(got, want) {
				t.Errorf("the identity is\n%s\nwant it to hold\n%s", got, want)
			}
		})
	}
}
