package logql_test

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// levelFilterInWhereOrderDigests holds, per query, the SHA-256 of the
// statement a range aggregation lowers to with the WHERE-order fact set
// (chplan.SchemaStrategies.PrewhereInWhereOrder), so that a change to the
// arrangement a reordering server reads cannot move the statements of a
// fleet that keeps WHERE order.
var levelFilterInWhereOrderDigests = map[string]string{
	`sum(count_over_time({job="jsonapp"} | detected_level="unknown" [5m]))`:                                               "42ef4fe97928d8b74a929b60c082043f24802cdd0090da72ac120bbbfda712ed",
	`sum(count_over_time({job="jsonapp"} | detected_level="info" or detected_level="unknown" [5m]))`:                      "0f17fbca6686222ef5dc9764ef8fe6d7f477c60da2bda4adb63499c46f8a4431",
	`sum(count_over_time({job="jsonapp"} | detected_level!="info" [5m]))`:                                                 "7e6ae61bfa1abc5e1ebcf88b7ca8bb9c8b8daf14265364dccc6382a8b554b44e",
	`sum(count_over_time({job="jsonapp"} | detected_level=~"unknown" [5m]))`:                                              "770a9bbb1d4124b50c12d629ed33bf0b9e45a8849ad80520b81147e00641956e",
	`sum(count_over_time({job="jsonapp"} | detected_level!~"unknown" [5m]))`:                                              "e8715b185afbe5d4eea0a2a73403d7b1d7579e5200c44719c5b6b4524cd57e99",
	`sum(count_over_time({job="jsonapp"} | detected_level="unknown" |= "req" [5m]))`:                                      "94b8c2ad50b4eb7c74e55e9db4396b99818ac1a603b0accb74a2f077c3ca11e6",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" |= "error" [5m]))`:                          "7085c00a4e28ce744bff0206eb6f9805deda75e8ff922fb642621b14745d696f",
	`sum(count_over_time({service_name="tempo"} | detected_level=~"error|fatal" |= "request" [5m]))`:                      "3ea65e19172575ad14e9818ea8fe7b3b1f057171daa9f7d2b0c41b0721ebddb1",
	`sum(count_over_time({service_name="web-server"} | detected_level!="info" |= "error" [5m]))`:                          "78d3cf96f90ec3e90779a1bb601ac0c2983207aacba49ad409fab7ade36cbf95",
	`sum(count_over_time({service_name="tempo"} | detected_level!~"info|debug" |= "request" [5m]))`:                       "d7d5717ef1282983ed6a034b94635dc692a6177394e1dd4cab6c73d98cb5a962",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" or detected_level="warn" |= "error" [5m]))`: "0e5eef6d90a4fbc6f04a76d379abfc74c98381f1b9997eb6b49e4e308b51dd86",
	`sum(count_over_time({service_name="web-server"} |= "error" | detected_level="error" [5m]))`:                          "2f01e2cee6ba15cacadc626c79eec4b7e0f5481eb6174f9ceae8835dc917c99e",
	`sum by (detected_level) (count_over_time({service_name="web-server"} | detected_level=~"warn|error" [5m]))`:          "35090da9c632af25e50d8d529882a64cbb9f43db3ffa131d0aec4c4d535a6fb5",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" | json | status >= 400 [5m]))`:              "19c0bca9727558e0fc788faa01f839bfef6015dd23452a5bf5ee32d3f63c0a4b",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" | logfmt | status >= 400 [5m]))`:            "5de24dbe141b118ab8e8206a864960f1469d21ac73ac14683bf2793e082d1030",
	`sum(rate({service_name="tempo"} | detected_level=~"error|fatal" |= "status=500" [1m]))`:                              "760f0cc1eb7b4d042cf4659e3b87a3d3abb63456fbe31a197bfe86f098554e25",
	`sum(count_over_time({service_name="tempo"} | logfmt | detected_level="error" [5m]))`:                                 "3f104474442fa77ad86649409a9070e0240f3f5ce695e14df1e1c23891104ebb",
	`count(sum_over_time({service_name="tempo"} | detected_level="error" | logfmt | unwrap spans | status > 100 [5m]))`:   "37c6a8c046c778d746b7e2ad013a6e7bf0b120df17698acdcd72fc07b6e8eeae",
	`sum(count_over_time({job="wide"} | detected_level="fatal" | tenant!="t7" [5m]))`:                                     "06bf3479fa09dc9b21d31a365685d48497eefa5ad21430a1cffd5dc6163dcfb3",
	`sum(count_over_time({job="wide"} | detected_level="error" | tenant!="t7" |= "status=500" [5m]))`:                     "c24ed9d3f7b2bcbd15ed19f1376b57ac9a354adf8ab32546abe0681fc874d08e",
	`sum(count_over_time({job="wide"} | detected_level="error" | route="/api/r7" [5m]))`:                                  "6fab108edac489e24265ffe9a9c429629c137f719f42957ca37f0354fc20fa51",
	`sum(count_over_time({job="wide"} | detected_level=~"err.*" |= "error" [5m]))`:                                        "1e4ccfe8893f025ad81f0d3d6884aa83f26acf564dacb969593b614c2cb2a2a2",
	`sum(count_over_time({job="wide"} | tenant="t7" |= "status=500" [5m]))`:                                               "cc15b82c9ff4101fd847a96065715ed68b31af212483ed0170975db81e32260f",
	`sum(count_over_time({job="wide"} | tenant!="t7" [5m]))`:                                                              "78e5666ba73871d26267a729a3c7f26137c3f2e257e1ede38c533fee0ad52e83",
}

// TestRangeAggregationInWhereOrderStatementsArePinned pins the statement
// each query in levelFilterInWhereOrderDigests lowers to with the
// WHERE-order fact set, byte for byte.
func TestRangeAggregationInWhereOrderStatementsArePinned(t *testing.T) {
	t.Parallel()
	for query, want := range levelFilterInWhereOrderDigests {
		t.Run(query, func(t *testing.T) {
			t.Parallel()
			sql, _ := rangeAggregationSQLUnder(t, query, chplan.SchemaStrategies{PrewhereInWhereOrder: true})
			sum := sha256.Sum256([]byte(sql))
			if got := hex.EncodeToString(sum[:]); got != want {
				t.Errorf("in WHERE order, the statement's SHA-256 is %s, want %s: %s", got, want, sql)
			}
		})
	}
}

// TestLevelFilterUnderScanOrder pins a detected_level alternative after a
// stage in a range aggregation whose filters run in WHERE order: it matches
// the label the stage left, as an equality does.
func TestLevelFilterUnderScanOrder(t *testing.T) {
	t.Parallel()
	const query = `count_over_time({job="j"} | drop detected_level | detected_level="error" or detected_level="info" [1m])`
	sql, _ := rangeAggregationSQLUnder(t, query, chplan.SchemaStrategies{PrewhereInWhereOrder: true})
	if !strings.Contains(sql, "`otel_logs` WHERE ?)") {
		t.Errorf("the statement is\n%s\nwant its level filter to match no row", sql)
	}
}

// TestSeriesLevelIsOneColumn pins that the level of a series and the one of the
// record it falls back to are one column, as ClickHouse analyses every SELECT of
// a statement, and two where a filter or a grouping reads the record's own.
func TestSeriesLevelIsOneColumn(t *testing.T) {
	t.Parallel()
	const own = "AS `_logql_projected_level`"
	for query, two := range map[string]bool{
		`count_over_time({service_name="a"}[5m])`:                                            false,
		`sum_over_time({service_name="a"} | logfmt | unwrap n [5m])`:                         false,
		`avg_over_time({job="a"} | logfmt | unwrap n [5m]) by (level)`:                       false,
		`avg_over_time({job="a"} | logfmt | unwrap n [5m]) without (pod)`:                    false,
		`count_over_time({service_name="a"} | logfmt | detected_level=~"warn|error" [5m])`:   true,
		`max by (level) (count_over_time({job="a"} | logfmt | keep detected_level, x [5m]))`: true,
	} {
		sql, _ := rangeAggregationSQL(t, query)
		if got := strings.Contains(sql, own); got != two {
			t.Errorf("%s: the level of the stream has a column of its own: %t, want %t: %s", query, got, two, sql)
		}
	}
}
