package prom_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
)

// TestLabelFunctionArguments_NoSQL pins that reference Prometheus's
// argument checks of label_replace, label_join and count_values refuse the
// query at lowering: 422 errorType=execution with the reference's text,
// and not one statement reaches ClickHouse.
func TestLabelFunctionArguments_NoSQL(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ query, want string }{
		{`label_replace(up, "dst", "$1", "src", "(")`, "invalid regular expression in label_replace(): ("},
		{`label_replace(up, "", "$1", "src", "(.*)")`, "invalid destination label name in label_replace(): "},
		{`label_join(up, "d", ",", "")`, "invalid source label name in label_join(): "},
		{`label_join(up, "", ",", "job")`, "invalid destination label name in label_join(): "},
		{`count_values("", up)`, `invalid label name ""`},
	} {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			q := &stubQuerier{}
			srv := newServer(q)
			t.Cleanup(srv.Close)
			resp, err := http.Get(srv.URL + "/api/v1/query?query=" + url.QueryEscape(tc.query))
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			defer resp.Body.Close()
			var body queryResponse
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.StatusCode != http.StatusUnprocessableEntity || body.ErrorType != "execution" || body.Error != tc.want {
				t.Fatalf("got %d %s %q; want 422 execution %q", resp.StatusCode, body.ErrorType, body.Error, tc.want)
			}
			if len(q.allSQL) != 0 || q.lastSQL != "" {
				t.Fatalf("statements sent to ClickHouse: %q", q.allSQL)
			}
		})
	}
}
