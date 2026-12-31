//go:build chdb_agpl_oracle

package logql

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"

	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/logql"
)

// aggregatedOperands are what a vector aggregation reads. In them R is a range
// aggregation, and SEL its selector.
var aggregatedOperands = []string{
	`R`,
	`R * 2`,
	`2 * R`,
	`R - 1`,
	`2 / R`,
	`R ^ 2`,
	`R % 3`,
	`(R * 2) + 1`,
	`R > 2`,
	`2 < R`,
	`R > bool 2`,
	`R * 2 > 9`,
	`rate(SEL[5m]) * 60`,
	`count_over_time(SEL[5m] offset 1m) * 2`,
	`count_over_time(SEL[5m] offset 1m)`,

	`R / R`,
	`R > bool R`,
	`R + bytes_over_time(SEL[5m])`,
	`R / on (job, pod, service_name, detected_level) R`,
	`R / on (job) group_left () sum by (job) (R)`,
	`sum by (job) (R) - ignoring (pod, service_name, detected_level) group_right () R`,
	`sum by (job) (R) / sum by (job) (count_over_time(SEL[2m]))`,
	`sum(R) / count(R)`,
	`R and R > 3`,
	`R unless R > 3`,
	`R > 3 or sum by (job) (R)`,
	`R and on (job) (sum by (job) (R) > 20)`,
	`R or vector(3)`,

	`sum(R)`,
	`sum by (job) (R)`,
	`max by (job, service_name) (R)`,
	`avg by (detected_level, pod) (R)`,
	`sum by (job, pod) (R) * 2`,
	`count without (pod) (R)`,
	`max without (service_name) (R * 2)`,

	`topk(2, R)`,
	`topk by (job) (1, R)`,
	`bottomk(3, R * 2)`,
	`sort(R)`,
	`sort_desc(sum by (job, pod) (R))`,

	`label_replace(R, "x", "$1", "pod", "(.).*")`,
	`label_replace(R, "job", "same", "pod", ".*")`,
	`label_replace(sum by (job, pod) (R), "pod", "$1-x", "job", "(.*)")`,

	`count_over_time(SEL | logfmt [5m])`,
	`count_over_time(SEL | logfmt [5m]) * 2`,
	`max_over_time(SEL | logfmt | unwrap n [5m]) by (job, msg)`,
	`max_over_time(SEL | logfmt | unwrap n [5m]) without (pod) + 1`,
	`quantile_over_time(0.5, SEL | logfmt | unwrap n [5m]) * 2`,
	`absent_over_time(SEL | job="none" [5m])`,
	`vector(1)`,
	`vector(1) * 2`,
}

// operandAggregations read an operand, IN. The topk keeps every group of a step,
// as the reference does not settle which of two equal ones it keeps.
var operandAggregations = []string{
	`sum(IN)`,
	`count(IN)`,
	`avg(IN)`,
	`min(IN)`,
	`max(IN)`,
	`stddev(IN)`,
	`stdvar by (job) (IN)`,
	`sum by (job) (IN)`,
	`max by (job, service_name) (IN)`,
	`count by (detected_level) (IN)`,
	`sum by (msg, x) (IN)`,
	`sum by (absent) (IN)`,
	`avg by () (IN)`,
	`sum without (pod) (IN)`,
	`max without (service_name, job) (IN)`,
	`count without (detected_level, x) (IN)`,
	`sum without () (IN)`,
	`sum by (job) (IN) * 2`,
	`max(sum by (job) (IN))`,
	`sum by (job) (sum by (job, pod) (IN))`,
	`topk(5, sum by (job, pod) (IN))`,
	`sum by (job) (IN) / on (job) count by (job) (IN)`,
	`sum by (y) (label_replace(sum by (job) (IN), "y", "$1", "job", "(.*)"))`,
}

// Every query takes the lane too long: it runs one in operandsMatrixStep, which
// each operand, each aggregation and each kind of query meet in turn.
const operandsMatrixStep = 13

// operandsSelector selects every row of [operandsTable].
const operandsSelector = `{service_name=~"alpha|beta"}`

var operandNames = strings.NewReplacer("R", `count_over_time(`+operandsSelector+`[5m])`, "SEL", operandsSelector)

// operandsTable holds [seriesKeyStreams].
func operandsTable(t *testing.T) *sql.DB {
	t.Helper()
	var rows []string
	for _, s := range seriesKeyStreams {
		for i := range s.lines {
			line, at := s.line(i)
			rows = append(rows, logRow(at, s.columns, s.level, line, s.stored, nil))
		}
	}
	return logsTable(t, rows)
}

// requireOperandAnswer requires of ClickHouse what the reference's engine
// answers q with, or a refusal where it refuses.
func requireOperandAnswer(t *testing.T, db *sql.DB, streams []oracle.Stream, q oracle.Query) {
	t.Helper()
	name := fmt.Sprintf("%s step %v", q.Expr, q.Step)
	want, refusal := oracle.Evaluate(t, streams, q)
	got, err := clickHouseAnswer(t, db, q)
	switch {
	case refusal != nil && err != nil:
	case refusal != nil || err != nil:
		t.Errorf("%s: the reference refuses with %v, ClickHouse with %v", name, refusal, err)
	default:
		requireSameSamples(t, name, q, got, want)
	}
}

// TestAggregationOverOperandsMatchesReference crosses the aggregations with what
// they read, as an instant and as a range query.
func TestAggregationOverOperandsMatchesReference(t *testing.T) {
	db, streams := operandsTable(t), seriesKeyReferenceStreams("service_name", false)
	for o, operand := range aggregatedOperands {
		for a, aggregation := range operandAggregations {
			for k, q := range []oracle.Query{seriesKeyInstant, seriesKeyGrid} {
				if (o+a+k)%operandsMatrixStep != 0 {
					continue
				}
				q.Expr = strings.ReplaceAll(aggregation, "IN", operandNames.Replace(operand))
				requireOperandAnswer(t, db, streams, q)
			}
		}
	}
}

// TestAggregationOverOperandsAnswers is the queries that answered an error, or
// one point for all the steps of a range query.
func TestAggregationOverOperandsAnswers(t *testing.T) {
	db, streams := operandsTable(t), seriesKeyReferenceStreams("service_name", false)
	for _, template := range []string{
		`sum(rate(SEL[5m]) * 60)`,
		`sum by (job) (rate(SEL[5m]) * 60)`,
		`sum by (job) (60 * (rate(SEL[5m]) + 1))`,
		`sum without (job) (R > bool 2)`,
		`sum by (x) (label_replace(R, "x", "$1", "service_name", "(.).*"))`,
		`sum(R / R)`,
		`sum(sum by (job) (R) / count by (job) (R))`,
		`max(topk(3, R))`,
		`sum(R and R > 1)`,

		`sum by (job) (max by (job) (R))`,
		`sum by (job) (sum (R))`,
		`sum without (job) (max by (job, detected_level) (R))`,
		`sum by (job) (topk(2, R))`,
		`max by (job) (R * 2)`,
		`sum by (job) (vector(1))`,
	} {
		for _, q := range []oracle.Query{seriesKeyInstant, seriesKeyGrid} {
			q.Expr = operandNames.Replace(template)
			requireOperandAnswer(t, db, streams, q)
		}
	}
}

// requireSameSamples requires that got, the answer to q, is want. The HTTP
// response stamps the samples of an instant query.
func requireSameSamples(t *testing.T, name string, q oracle.Query, got, want []oracle.Result) {
	t.Helper()
	if !q.IsRange() {
		for i := range got {
			got[i].TMillis = q.End.UnixMilli()
		}
	}
	slices.SortFunc(got, compareSamples)
	slices.SortFunc(want, compareSamples)
	if !slices.EqualFunc(got, want, sameSample) {
		t.Errorf("%s: the answer differs from the reference's\n got  %v\n want %v", name, got, want)
	}
}
