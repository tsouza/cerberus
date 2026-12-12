//go:build chdb

package prom_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclienttest"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// dottedLabelSeries are series whose data-point attributes hold dotted
// label names, `service.name` among them, with the ServiceName column
// left empty.
func dottedLabelSeries() []vmSeedSeries {
	series := []vmSeedSeries{}
	for _, s := range []struct {
		team, route string
		value       float64
	}{{"api", "/users", 1}, {"api", "/orders", 2}, {"web", "/users", 4}} {
		labels := map[string]string{
			"__name__": "compat_dotted_labels", "job": "dotted_labels",
			"team.name": s.team, "http.route": s.route, "service.name": "svc-" + s.team,
		}
		series = append(series, vmSeedSeries{labels, s.value, 0, 5 * time.Minute, false, nil})
	}
	return series
}

// resourceLabelSeries are series whose dotted label is a resource
// attribute: compat_resource_labels{job, i} under k8s.namespace.name.
var resourceLabelSeries = []struct {
	i, namespace string
	value        float64
}{{"1", "ns-a", 1}, {"2", "ns-a", 2}, {"3", "ns-b", 4}}

// seriesIdentitySeed is the vector-matching seed with the dotted-label
// series added, and the resource-attribute series inserted beside it.
func seriesIdentitySeed(t *testing.T) (string, []oracle.Series) {
	t.Helper()
	seed, series := vmSeedOf(t, append(vmSeriesSet(), dottedLabelSeries()...))
	var rows []string
	for _, r := range resourceLabelSeries {
		labels := map[string]string{"__name__": "compat_resource_labels", "job": "resource_labels", "i": r.i, "k8s.namespace.name": r.namespace}
		os := oracle.Series{Labels: labels}
		for at := time.Duration(0); at <= 5*time.Minute; at += vmScrapeInterval {
			stamp := vmSeedStart.Add(at)
			os.Points = append(os.Points, oracle.Point{TMillis: stamp.UnixMilli(), Value: r.value})
			rows = append(rows, fmt.Sprintf("('compat_resource_labels', map('job', 'resource_labels', 'i', '%s'), map('k8s.namespace.name', '%s'), toDateTime64('%s', 9), %g)",
				r.i, r.namespace, stamp.Format("2006-01-02 15:04:05"), r.value))
		}
		series = append(series, os)
	}
	seed += "\nINSERT INTO otel_metrics_gauge (MetricName,Attributes,ResourceAttributes,TimeUnix,Value) VALUES\n" + strings.Join(rows, ",\n") + ";"
	return seed, series
}

// TestSeriesIdentityParity_ChDB pins how cerberus forms a series'
// identity against the Prometheus reference engine through the HTTP
// handler: a dotted label name in a grouping or matching list (#4818) or
// a label function's argument (#4827) names the label a matcher names, a
// `service.name` attribute stays a label when the ServiceName column is
// empty (#4829), and one metric stored under two OTel spellings is one
// series (#4807). Cerberus spells a dotted label name with underscores on
// the wire, which assertVectorMatchingParity reads the reference's
// answer through.
func TestSeriesIdentityParity_ChDB(t *testing.T) {
	seed, series := seriesIdentitySeed(t)
	client := chclienttest.NewChDB(t)
	client.Seed(t, seed)
	server, _ := newResolvedServer(t, client)

	const firstWindowEnd = 5 * time.Minute
	pinned := vmSeedStart.Add(4 * time.Minute).Unix()
	exprs := []string{
		// #4818.
		`sum by (http.route) (compat_dotted_labels)`,
		`sum by ("http.route") (compat_dotted_labels)`,
		`sum by (team.name) (compat_dotted_labels)`,
		`count without (http.route) (compat_dotted_labels)`,
		`sum by (team.name) (compat_dotted_labels) / on (team.name) count by (team.name) (compat_dotted_labels)`,
		`compat_dotted_labels * on (team.name, http.route) group_left () compat_dotted_labels`,
		`compat_dotted_labels / ignoring (http.route) group_left sum without (http.route) (compat_dotted_labels)`,
		`compat_dotted_labels * on (team.name) group_left (service.name) group by (team.name, service.name) (compat_dotted_labels)`,
		`group by (team.name, service.name) (compat_dotted_labels) * on (team.name) group_right (service.name) compat_dotted_labels`,
		`topk by (team.name) (1, compat_dotted_labels)`,
		`compat_dotted_labels{http.route="/users"}`,
		`sum by (k8s.namespace.name) (compat_resource_labels)`,
		`count without (k8s.namespace.name) (compat_resource_labels)`,
		`compat_resource_labels{k8s.namespace.name="ns-a"}`,
		// #4827.
		`label_replace(compat_dotted_labels, "dst", "$1", "http.route", "(.*)")`,
		`label_replace(compat_dotted_labels, "a.b", "$1", "http.route", "(.*)")`,
		`sum by (a.b) (label_replace(compat_dotted_labels, "a.b", "$1", "http.route", "(.*)"))`,
		`label_join(compat_dotted_labels, "dst", ",", "http.route", "team.name")`,
		`sort_by_label(compat_dotted_labels, "http.route")`,
		`count_values("a.b", compat_dotted_labels)`,
		`sum by (a.b) (count_values("a.b", compat_dotted_labels))`,
		// #4829.
		`compat_dotted_labels`,
		`sum by (service.name) (compat_dotted_labels)`,
		`compat_dotted_labels{service.name="svc-api"}`,
		// #4807.
		`sp_m`,
		`{__name__=~"sp_m|nosuch"}`,
		`sum(sp_m)`,
		`sum({__name__=~"sp_m|nosuch"})`,
		`count({__name__=~"sp_m|nosuch"})`,
		`timestamp({__name__=~"sp_m|nosuch"})`,
		fmt.Sprintf(`{__name__=~"sp_m|nosuch"} @ %d`, pinned),
		fmt.Sprintf(`timestamp({__name__=~"sp_m|nosuch"} @ %d)`, pinned),
		`{__name__=~"hsp_exp_hist|nosuch"}`,
		`{__name__=~"nm_a|nm_b|sp_m"}`,
	}
	for _, expr := range exprs {
		at := vmSeedStart.Add(firstWindowEnd)
		for _, q := range []vmQuery{
			{expr: expr, start: at, end: at},
			{expr: expr, start: vmSeedStart, end: at, step: time.Minute},
		} {
			name := expr + "/instant"
			if q.step > 0 {
				name = expr + "/range"
			}
			t.Run(name, func(t *testing.T) {
				assertVectorMatchingParity(t, server.URL, series, q)
			})
		}
	}
}

// TestSortByDottedLabelOrder_ChDB pins the ORDER sort_by_label and
// sort_by_label_desc answer when they name dotted labels (#4827), which
// assertVectorMatchingParity's sorted comparison does not read: the
// reference engine's series (the oracle answers them sorted by label set),
// ordered by the named labels' values, ascending or descending.
func TestSortByDottedLabelOrder_ChDB(t *testing.T) {
	seed, series := seriesIdentitySeed(t)
	client := chclienttest.NewChDB(t)
	client.Seed(t, seed)
	server, _ := newResolvedServer(t, client)
	at := vmSeedStart.Add(5 * time.Minute)
	for _, c := range []struct {
		fn   string
		desc bool
	}{{"sort_by_label", false}, {"sort_by_label_desc", true}} {
		expr := c.fn + `(compat_dotted_labels, "http.route", "team.name")`
		t.Run(expr, func(t *testing.T) {
			reference, err := oracle.Evaluate(t, series, oracle.Query{Expr: expr, Start: at, End: at})
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			for _, sample := range reference {
				want = append(want, sample.Labels["http.route"]+" "+sample.Labels["team.name"])
			}
			slices.Sort(want)
			if c.desc {
				slices.Reverse(want)
			}
			params := url.Values{"query": {expr}, "time": {at.Format(time.RFC3339)}}
			response, err := http.Get(server.URL + "/api/v1/query?" + params.Encode()) //nolint:noctx // test-local server
			if err != nil {
				t.Fatal(err)
			}
			var parsed struct {
				Data struct {
					Result []struct {
						Metric map[string]string `json:"metric"`
					} `json:"result"`
				} `json:"data"`
			}
			if err := json.Unmarshal([]byte(readBody(t, response)), &parsed); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, s := range parsed.Data.Result {
				got = append(got, s.Metric["http_route"]+" "+s.Metric["team_name"])
			}
			if !slices.Equal(got, want) {
				t.Fatalf("%s: cerberus order %q, want %q", expr, got, want)
			}
		})
	}
}
