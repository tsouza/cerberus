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
	`sum(count_over_time({service_name="web-server"} | detected_level="error" |= "error" [5m]))`:                          "c1d5d175b80a329b1ac08c9363ada62cd1fd395708f7db998a7db643ddaefecd",
	`sum(count_over_time({service_name="tempo"} | detected_level=~"error|fatal" |= "request" [5m]))`:                      "32acc86c177a98cc69868f3c1d9454a5c2ecb70eaf9683adc2230b031bf2e605",
	`sum(count_over_time({service_name="web-server"} | detected_level!="info" |= "error" [5m]))`:                          "471c9ceb21bbd863f6982c3ad3793aacb14873135dbd9de02383a2858f3a0f46",
	`sum(count_over_time({service_name="tempo"} | detected_level!~"info|debug" |= "request" [5m]))`:                       "3466b36bee1a7ac82579754337d3f34321b96fb7ab983168173811445c24a8a3",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" or detected_level="warn" |= "error" [5m]))`: "65f995812f7fef4f8fcfed6880593345d153f4b56106898cf77888855e28eb35",
	`sum(count_over_time({service_name="web-server"} |= "error" | detected_level="error" [5m]))`:                          "2e2b36adae7b83304eea37786b9666062a71b56022f9ed386d09d172244dbe0c",
	`sum by (detected_level) (count_over_time({service_name="web-server"} | detected_level=~"warn|error" [5m]))`:          "acd1bac3f064f4413138e58f2d8989e0b0e1ae0fc747ff6528b3aee82002d9b3",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" | json | status >= 400 [5m]))`:              "4ab472dd5cf3834ed307c659be960f83d95dd48b75c0fae6a6d842ef52512416",
	`sum(count_over_time({service_name="web-server"} | detected_level="error" | logfmt | status >= 400 [5m]))`:            "a22dd568279a6f0cc3fe0ccaaecce46af487a67ec9d6103c1e676bb2b8edd79c",
	`sum(rate({service_name="tempo"} | detected_level=~"error|fatal" |= "status=500" [1m]))`:                              "67754f8532af0fbc3ee6640a277449a8f108ece8b1ba6064026482bc92f16e98",
	`sum(count_over_time({service_name="tempo"} | logfmt | detected_level="error" [5m]))`:                                 "18eacc158b7bb85b7e3c71881f12df1d5fb867ef42026fa7adc94f52b3f15185",
	`count(sum_over_time({service_name="tempo"} | detected_level="error" | logfmt | unwrap spans | status > 100 [5m]))`:   "d1d667dbf87e4b9f8f3321de29347e8731575e292e4930cf09e96986ac263444",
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
