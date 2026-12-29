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
	`sum(count_over_time({job="jsonapp"} | detected_level="unknown" [5m]))`:                                               "d6ffc238ca94d1eaba6550c6c15c9b73081627d84aa608077955317ba16cf03f",
	`sum(count_over_time({job="jsonapp"} | detected_level="info" or detected_level="unknown" [5m]))`:                      "f0b95a593bdc764d71db30be85ad8b406835d160a3c4154e617573eb28abd9cc",
	`sum(count_over_time({job="jsonapp"} | detected_level!="info" [5m]))`:                                                 "f3a4b6bd9b1adc209b81d522d7a54879f0bb7cdf72e4d72743b68d3786d72618",
	`sum(count_over_time({job="jsonapp"} | detected_level=~"unknown" [5m]))`:                                              "e8fe16d567e6d9bb35d9b4da51e666e220dd15faac6ecdb9c9092500de9a68a7",
	`sum(count_over_time({job="jsonapp"} | detected_level!~"unknown" [5m]))`:                                              "22ce44c9b0e2ee092aa96481a2733ac27633d9134a405ea59a823ab805d90a09",
	`sum(count_over_time({job="jsonapp"} | detected_level="unknown" |= "req" [5m]))`:                                      "38de428e5e1b88b74b3b6d43212bdf7564fe6344b66a2066695a71412bef9556",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" |= "error" [5m]))`:                          "e51bfefb4228e136dbe09df2bc9383863ec61306fd67c98c0b78fb27893f3b32",
	`sum(count_over_time({service_name="tempo"} | detected_level=~"error|fatal" |= "request" [5m]))`:                      "0ae7fd3544f5ce0ed127c9c037cb69638377335ab9328acba8a42cd52cf90685",
	`sum(count_over_time({service_name="web-server"} | detected_level!="info" |= "error" [5m]))`:                          "43165fe89bb4826bbc5b3cee901630a6c0d92dbe447682d2b06509970338498f",
	`sum(count_over_time({service_name="tempo"} | detected_level!~"info|debug" |= "request" [5m]))`:                       "c309f13573a48a8ec353fc7358487f41262f0262383dbff4712957fb3d011893",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" or detected_level="warn" |= "error" [5m]))`: "c695919063dcf61690bcb7f195e42aaae444fe0f84040c177207cb55ac753117",
	`sum(count_over_time({service_name="web-server"} |= "error" | detected_level="error" [5m]))`:                          "1b9ba27e6e4f2f622ecf5044e085ebe03d4019ef8c64052b6f45c518831aefe0",
	`sum by (detected_level) (count_over_time({service_name="web-server"} | detected_level=~"warn|error" [5m]))`:          "35090da9c632af25e50d8d529882a64cbb9f43db3ffa131d0aec4c4d535a6fb5",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" | json | status >= 400 [5m]))`:              "19c0bca9727558e0fc788faa01f839bfef6015dd23452a5bf5ee32d3f63c0a4b",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" | logfmt | status >= 400 [5m]))`:            "5de24dbe141b118ab8e8206a864960f1469d21ac73ac14683bf2793e082d1030",
	`sum(rate({service_name="tempo"} | detected_level=~"error|fatal" |= "status=500" [1m]))`:                              "8990ed3507782bcde0ec22be90420e2c2bb5ee25ddeb883b91653118dfe54b72",
	`sum(count_over_time({service_name="tempo"} | logfmt | detected_level="error" [5m]))`:                                 "3f104474442fa77ad86649409a9070e0240f3f5ce695e14df1e1c23891104ebb",
	`count(sum_over_time({service_name="tempo"} | detected_level="error" | logfmt | unwrap spans | status > 100 [5m]))`:   "d2e26bf8fde38038570eeecf3ba6e21219a6496fe7c3a5c78b101a29e3df49e0",
	`sum(count_over_time({job="wide"} | detected_level="fatal" | tenant!="t7" [5m]))`:                                     "40617b97a161442ffa878fad837682612fd74e0f3f11cd8d73b1a4b706757372",
	`sum(count_over_time({job="wide"} | detected_level="error" | tenant!="t7" |= "status=500" [5m]))`:                     "79e6304cf14b10509323ec127c5ad04e0af3d6184f9eebcb02db5b80366c0576",
	`sum(count_over_time({job="wide"} | detected_level="error" | route="/api/r7" [5m]))`:                                  "e62969c43e43afecbef8f66d4ab90157c25e4aea0f823f9666b49ab3b59f91ad",
	`sum(count_over_time({job="wide"} | detected_level=~"err.*" |= "error" [5m]))`:                                        "d02795bf5abf612ab6d3f3d5be6292f27e484c6e97b9d3ce10f669857ff44d33",
	`sum(count_over_time({job="wide"} | tenant="t7" |= "status=500" [5m]))`:                                               "80361d5438a2cbbee5c7caae0a0a821ff11803b2f42a0271465d663d984e7155",
	`sum(count_over_time({job="wide"} | tenant!="t7" [5m]))`:                                                              "377714d2410c29aa08dc1dbe58ca52d2390522324083c23b4a9f337d681b9fdb",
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
