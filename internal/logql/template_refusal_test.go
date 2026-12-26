package logql_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/api/httperr"
	"github.com/tsouza/cerberus/internal/logql"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestParseRefusesTemplatesAsBadData pins how a query whose stage the
// lowering cannot build reaches the client: a 400, with the reference's
// own wording for the stage it could not build, for a log query and a
// metric query alike.
func TestParseRefusesTemplatesAsBadData(t *testing.T) {
	t.Parallel()
	l := &logql.Lang{Schema: schema.DefaultOTelLogs()}
	for _, tc := range []struct {
		query, want string
	}{
		{`{job="api"} | line_format "{{ fromJson .x }}"`, `invalid line template: template: line:1:3: function "fromJson" is not supported`},
		{`sum(count_over_time({job="api"} | line_format "{{ range . }}{{ end }}" [5m]))`, `invalid line template: template: line:1:9: range is not supported`},
		{`{job="api"} | line_format "{{ (fromJson .x).y }}"`, `invalid line template: template: line:1:4: function "fromJson" is not supported`},
		{`{job="api"} | line_format "{{ nope .x }}"`, `invalid line template: template: line:1: function "nope" not defined`},
		{`{job="api"} | label_format lvl="{{ addf 1 .level }}"`, `invalid template for label 'lvl': template: label:1:3: function "addf" is not supported`},
		{`{job="api"} | label_format __error__="x"`, `__error__ cannot be formatted`},
		{`{job="api"} | label_format a="1", a=b`, `multiple label name 'a' not allowed in a single format operation`},
	} {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			_, _, err := l.Parse(context.Background(), tc.query)
			var he *httperr.Error
			if !errors.As(err, &he) {
				t.Fatalf("Parse(%q) = %v, want an *httperr.Error", tc.query, err)
			}
			if he.Status != http.StatusBadRequest {
				t.Errorf("status = %d, want %d", he.Status, http.StatusBadRequest)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not carry %q", err, tc.want)
			}
		})
	}
}
