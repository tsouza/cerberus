//go:build chdb

package prom_test

import (
	"fmt"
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
	lowered, _ := newResolvedServerWith(t, client, true)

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
			// The native lowerers read a range selector through the
			// native resample, which merges stored spellings itself.
			t.Run(name+"/native", func(t *testing.T) {
				assertVectorMatchingParity(t, lowered.URL, series, q)
			})
		}
	}
}
