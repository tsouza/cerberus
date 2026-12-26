package logql_test

import (
	"crypto/sha256"
	"encoding/hex"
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
	`sum(count_over_time({service_name="web-server"} | detected_level="error" |= "error" [5m]))`:                          "88833ba8ee983a61b387bec3267759a618c0dc335db4e72bbe4b55261fde8979",
	`sum(count_over_time({service_name="tempo"} | detected_level=~"error|fatal" |= "request" [5m]))`:                      "2327100ec4e4da4d133ab8943bb2fda13087f9752c218c004479629ddfd42893",
	`sum(count_over_time({service_name="web-server"} | detected_level!="info" |= "error" [5m]))`:                          "bc267e6f6925d39a10106e802e5c4f5bc6eed8d31799a2f69705381787e486d8",
	`sum(count_over_time({service_name="tempo"} | detected_level!~"info|debug" |= "request" [5m]))`:                       "298b157e3d936e61f8315809b0bb8b3c9d19c1131a8108de17bc27653e5b955c",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" or detected_level="warn" |= "error" [5m]))`: "02eb5e2d828b8d04c0344f44bcdb36c608dbb2b9bbeea396ffe47a4558c65289",
	`sum(count_over_time({service_name="web-server"} |= "error" | detected_level="error" [5m]))`:                          "21099f98b0f14288507dd61df15be0ee6d5ba332e64e2646c37edc6265665182",
	`sum by (detected_level) (count_over_time({service_name="web-server"} | detected_level=~"warn|error" [5m]))`:          "21205d488c2eb6e975d761a763491f9e3fdfb9acdc9533f47fd47d91ac665c80",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" | json | status >= 400 [5m]))`:              "4b52625a570a1afaba52ba5ef46bee7497965bda0d9e7749cc176ef7085d6a8a",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" | logfmt | status >= 400 [5m]))`:            "643aa2a7fdb6f8af20f94270a3ff584f94cb11ae5ea353d88d74f958e5232207",
	`sum(rate({service_name="tempo"} | detected_level=~"error|fatal" |= "status=500" [1m]))`:                              "ca294f060f7eb3e00d5ebbad0783df9e8df4bfc0d220edf6f32de925711d500f",
	`sum(count_over_time({service_name="tempo"} | logfmt | detected_level="error" [5m]))`:                                 "9469fbe5bee27b8d54f71a903709c2facaa4ada673e6f2a9776cab9550662e5c",
	`count(sum_over_time({service_name="tempo"} | detected_level="error" | logfmt | unwrap spans | status > 100 [5m]))`:   "2d3579e5f65b56e84f0c65ca24baf3388d8780c78f76094525ee54fe801eb62d",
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
