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
	`sum(count_over_time({service_name="web-server"} | detected_level="error" |= "error" [5m]))`:                          "46b07f63776525b11566399011d5655657b44861337be91911677f7129af4fb9",
	`sum(count_over_time({service_name="tempo"} | detected_level=~"error|fatal" |= "request" [5m]))`:                      "97227df02c7516a68049e7f459b89c36793fbdd7941b918f12402884632cc574",
	`sum(count_over_time({service_name="web-server"} | detected_level!="info" |= "error" [5m]))`:                          "6dac28dfa2afa18bc9e5ddc13a4e21509897662fd4152a059d53515a43e611f5",
	`sum(count_over_time({service_name="tempo"} | detected_level!~"info|debug" |= "request" [5m]))`:                       "757436b2b20554c3d48e0cc232e0a91459d55e5476a61db7065b144e01ae2414",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" or detected_level="warn" |= "error" [5m]))`: "9a862c54afe2e90f8cde02e161a4be764c7446b965469d1702be3b0e1ce4f6e9",
	`sum(count_over_time({service_name="web-server"} |= "error" | detected_level="error" [5m]))`:                          "c6997fa2a96a559b75ecb3e17642fb628f4876defc4663bf829bab8aa09ed968",
	`sum by (detected_level) (count_over_time({service_name="web-server"} | detected_level=~"warn|error" [5m]))`:          "43904b247908f134fb5d97e44c98f05038e99d699687ef052b58b34fd8d46345",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" | json | status >= 400 [5m]))`:              "d1890b41152b1acf32224c96dc7a32c1c5c08f2b2631b5ae548566cf10225d47",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" | logfmt | status >= 400 [5m]))`:            "91c8c0a1e7d907b55e361c8d9a640ccabacf9e2032f52ec01fc81f796c6c4170",
	`sum(rate({service_name="tempo"} | detected_level=~"error|fatal" |= "status=500" [1m]))`:                              "ebd98586b6df6b4ad46cf203487d1fc532c4127a2cfa11de870c041fd0babd88",
	`sum(count_over_time({service_name="tempo"} | logfmt | detected_level="error" [5m]))`:                                 "17c9282de711c96e9066a984d163708000f3c94f869a0e2f950f188864f9d6de",
	`count(sum_over_time({service_name="tempo"} | detected_level="error" | logfmt | unwrap spans | status > 100 [5m]))`:   "6073986aad03cf301cce8549bb7fd465c32a4d3a067d4e45e1a467241c6ca002",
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
