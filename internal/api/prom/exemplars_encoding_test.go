package prom

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	jsoniter "github.com/json-iterator/go"
	"github.com/prometheus/prometheus/util/jsonutil"

	"github.com/tsouza/cerberus/internal/chclient"
)

// TestGroupExemplars_TraceIDByteExactPassthrough pins the trace_id / span_id
// encoding contract at the PromQL exemplars wire boundary: cerberus's
// storage layer (schema.Traces.TraceIDColumn / schema.Logs.TraceIDColumn /
// the metrics Exemplars.TraceId Nested field, all `String` columns the
// upstream OTel ClickHouse Exporter fills via `hex.EncodeToString` — a
// canonical, lowercase, zero-padded 32-char hex form for trace IDs and
// 16-char hex for span IDs — is the SAME representation cerberus's Tempo
// head accepts as a `/api/traces/{id}` lookup key (see
// internal/api/tempo/traceid_hex_test.go's "already_32_hex" case, whose
// `normaliseTraceID` leaves that exact form unchanged).
//
// The wire chain from ClickHouse to the Prometheus `/api/v1/query_exemplars`
// envelope is: chclient.ExemplarRow.TraceID (scanned positionally, no
// transform) -> groupExemplars -> projectExemplar -> Exemplar.Labels["trace_id"].
// Nothing on that path may fold case, strip leading zeros, or otherwise
// reshape the value — any such mutation would silently break the
// exemplar-to-trace correlation hop (a value cerberus itself wrote to CH
// becoming unrecognisable to cerberus's own Tempo head, or vice versa).
//
// This test constructs rows carrying the exact literal trace/span ID forms
// traceid_hex_test.go treats as canonical (including its zero-padded
// "tempo_real_world_stripped" case) plus an uppercase-hex row proving the
// Prometheus emit path performs no case-folding of its own (case
// normalisation, where it happens at all, is an INPUT-side Tempo lookup
// concern — internal/api/tempo's normaliseTraceID — never an emit-side
// mutation cerberus applies to a value already read verbatim from CH).
func TestGroupExemplars_TraceIDByteExactPassthrough(t *testing.T) {
	t.Parallel()

	const metricName = "http_request_duration_seconds_bucket"

	cases := []struct {
		name        string
		traceID     string
		spanID      string
		wantTraceID string
		wantSpanID  string
		wantTraceOK bool
		wantSpanOK  bool
	}{
		{
			// The exact padded form internal/api/tempo/traceid_hex_test.go's
			// "tempo_real_world_stripped" case normalises a stripped wire
			// value INTO. Pinning it here proves the two heads agree on
			// the canonical shape without either side needing to touch it.
			name:        "canonical_32_char_lowercase_hex",
			traceID:     "00af843259b0a78f5cbe59e11cbaf66b",
			spanID:      "0af843259b0a78f5",
			wantTraceID: "00af843259b0a78f5cbe59e11cbaf66b",
			wantSpanID:  "0af843259b0a78f5",
			wantTraceOK: true,
			wantSpanOK:  true,
		},
		{
			// Leading zeros MUST survive — the exact defect issue #209
			// fixed on the Tempo emit side (stripLeadingHexZeros violated
			// the OTel/Tempo spec). The Prometheus exemplars path must
			// never introduce that same defect independently.
			name:        "leading_zeros_preserved",
			traceID:     "0000000000000000000000000000abcd",
			spanID:      "000000000000abcd",
			wantTraceID: "0000000000000000000000000000abcd",
			wantSpanID:  "000000000000abcd",
			wantTraceOK: true,
			wantSpanOK:  true,
		},
		{
			// Cerberus's own storage columns are always lowercase (the
			// exporter writes hex.EncodeToString, which is lowercase), but
			// the wire path must not itself fold case on whatever string it
			// is handed — proving projectExemplar is a pure passthrough,
			// not a normaliser (normalisation, where warranted, is
			// internal/api/tempo's INPUT-side job, not the Prometheus
			// head's emit-side job).
			name:        "case_not_folded",
			traceID:     "AF843259B0A78F5CBE59E11CBAF66B0",
			spanID:      "AF843259B0A78F5C",
			wantTraceID: "AF843259B0A78F5CBE59E11CBAF66B0",
			wantSpanID:  "AF843259B0A78F5C",
			wantTraceOK: true,
			wantSpanOK:  true,
		},
		{
			// Empty TraceID/SpanID columns (a data point exported with no
			// trace linkage) must drop the reserved key entirely rather
			// than surface an empty-string label — matching Prom's
			// documented behaviour for exemplars without trace linkage.
			name:        "empty_ids_drop_reserved_keys",
			traceID:     "",
			spanID:      "",
			wantTraceOK: false,
			wantSpanOK:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rows := []chclient.ExemplarRow{
				{
					MetricName:         metricName,
					Attributes:         map[string]string{"job": "api"},
					ServiceName:        "checkout",
					Timestamp:          time.Unix(1717999200, 0),
					Value:              0.5,
					TraceID:            tc.traceID,
					SpanID:             tc.spanID,
					ExemplarAttributes: map[string]string{},
				},
			}

			series := groupExemplars(rows)
			if len(series) != 1 {
				t.Fatalf("len(series) = %d; want 1", len(series))
			}
			if len(series[0].Exemplars) != 1 {
				t.Fatalf("len(exemplars) = %d; want 1", len(series[0].Exemplars))
			}
			labels := series[0].Exemplars[0].Labels

			gotTraceID, gotTraceOK := labels["trace_id"]
			if gotTraceOK != tc.wantTraceOK {
				t.Fatalf("trace_id present = %v; want %v (labels=%+v)", gotTraceOK, tc.wantTraceOK, labels)
			}
			if tc.wantTraceOK && gotTraceID != tc.wantTraceID {
				t.Errorf("trace_id = %q; want %q (byte-exact passthrough of the CH column value)", gotTraceID, tc.wantTraceID)
			}

			gotSpanID, gotSpanOK := labels["span_id"]
			if gotSpanOK != tc.wantSpanOK {
				t.Fatalf("span_id present = %v; want %v (labels=%+v)", gotSpanOK, tc.wantSpanOK, labels)
			}
			if tc.wantSpanOK && gotSpanID != tc.wantSpanID {
				t.Errorf("span_id = %q; want %q (byte-exact passthrough of the CH column value)", gotSpanID, tc.wantSpanID)
			}
		})
	}
}

// TestTimestampSeconds_MatchesPrometheusMarshalTimestamp compares the
// exemplar wire timestamp with upstream's jsonutil.MarshalTimestamp over
// the whole range a DateTime64(9) row can carry (every int64 nanosecond),
// at the millisecond edges and at seeded random instants. Upstream's OTLP
// translator turns an exemplar's nanoseconds into milliseconds with
// truncating integer division (convertTimeStamp), so a sub-millisecond
// remainder never rounds up; an OTLP time is unsigned, so before 1970 the
// floor time.Time.UnixMilli takes is checked for its formatting only.
func TestTimestampSeconds_MatchesPrometheusMarshalTimestamp(t *testing.T) {
	t.Parallel()

	const nsPerMs = int64(time.Millisecond)
	ns := []int64{
		math.MinInt64, math.MaxInt64,
		time.Date(1800, time.January, 1, 0, 0, 0, 1, time.UTC).UnixNano(),
		0, 1, nsPerMs - 1, nsPerMs, nsPerMs + 1, 999 * nsPerMs, 1000 * nsPerMs, 1001 * nsPerMs,
		10*nsPerMs + nsPerMs/2, 1717999199*int64(time.Second) + 1999999,
		-1, -nsPerMs, -nsPerMs - 1, -999 * nsPerMs, -1000 * nsPerMs, -1500 * nsPerMs,
	}
	rng := rand.New(rand.NewPCG(4824, 4905))
	const randomInstants = 10000
	for range randomInstants {
		ns = append(ns, int64(rng.Uint64()))
	}
	for _, n := range ns {
		ts := time.Unix(0, n)
		// Upstream's convertTimeStamp for an OTLP (unsigned) time; the
		// floor below zero, where upstream has no ingest path.
		ms := n / nsPerMs
		if n < 0 && n%nsPerMs != 0 {
			ms--
		}
		want := jsoniter.NewStream(jsoniter.ConfigCompatibleWithStandardLibrary, nil, 0)
		jsonutil.MarshalTimestamp(ms, want)
		if got := timestampSeconds(ts).String(); got != string(want.Buffer()) {
			t.Fatalf("ns %d: timestamp %s, upstream writes %s", n, got, want.Buffer())
		}
	}
}

// TestGroupExemplars_OneExemplarPerMillisecond pins exemplar identity at
// upstream's resolution: two rows of one series whose times differ below
// the millisecond, with the same value and labels, are one exemplar
// (upstream stores milliseconds and exemplar.Equals drops the repeat),
// while a row a millisecond later is another.
func TestGroupExemplars_OneExemplarPerMillisecond(t *testing.T) {
	t.Parallel()

	base := time.Unix(1717999199, 0)
	row := func(offset time.Duration) chclient.ExemplarRow {
		return chclient.ExemplarRow{
			MetricName: "requests_total",
			Timestamp:  base.Add(offset),
			Value:      0.5,
			TraceID:    "abc123",
			SpanID:     "def456",
		}
	}
	rows := []chclient.ExemplarRow{
		row(1200 * time.Microsecond),
		row(1700 * time.Microsecond),
		row(2100 * time.Microsecond),
	}
	series := groupExemplars(rows)
	if len(series) != 1 {
		t.Fatalf("len(series) = %d; want 1", len(series))
	}
	var got []string
	for _, ex := range series[0].Exemplars {
		got = append(got, ex.Timestamp.String())
	}
	if want := []string{"1717999199.001", "1717999199.002"}; !slices.Equal(got, want) {
		t.Fatalf("exemplar timestamps = %v; want %v", got, want)
	}
}

// TestGroupExemplars_ValueIdentityFollowsUpstreamEquals pins the value half
// of exemplar identity to upstream's exemplar.Equals, which compares values
// with ==: 0 and -0 are one exemplar, and NaN equals nothing, so two NaN
// exemplars in one millisecond are two, while one NaN row read twice (two
// overlapping selectors) is still one.
func TestGroupExemplars_ValueIdentityFollowsUpstreamEquals(t *testing.T) {
	t.Parallel()

	base := time.Unix(1717999199, 0)
	row := func(v float64, offset time.Duration) chclient.ExemplarRow {
		return chclient.ExemplarRow{MetricName: "requests_total", Timestamp: base.Add(offset), Value: v, TraceID: "abc123", SpanID: "def456"}
	}
	for _, tc := range []struct {
		name string
		rows []chclient.ExemplarRow
		want []string
	}{
		{"zero and negative zero", []chclient.ExemplarRow{row(0, 0), row(math.Copysign(0, -1), 300*time.Nanosecond)}, []string{"0"}},
		{"two NaN exemplars", []chclient.ExemplarRow{row(math.NaN(), 0), row(math.NaN(), 300*time.Nanosecond)}, []string{"NaN", "NaN"}},
		{"one NaN row read twice", []chclient.ExemplarRow{row(math.NaN(), 0), row(math.NaN(), 0)}, []string{"NaN"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			series := groupExemplars(tc.rows)
			if len(series) != 1 {
				t.Fatalf("len(series) = %d; want 1", len(series))
			}
			var got []string
			for _, ex := range series[0].Exemplars {
				got = append(got, ex.Value)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("exemplar values = %v; want %v", got, tc.want)
			}
		})
	}
}
