package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/thirdparty/tempopb"
	v1 "github.com/tsouza/cerberus/internal/thirdparty/tempopb/common/v1"
)

// searchBody wraps one trace's spanSets JSON in a complete /api/search body.
func searchBody(spanSets string) []byte {
	return []byte(`{"traces":[{"traceID":"abc","startTimeUnixNano":"1000","durationMs":150,"spanSets":` + spanSets + `}]}`)
}

// spanWithAttributes is one complete spanset holding a single span that
// carries attrs.
func spanWithAttributes(attrs string) []byte {
	return searchBody(`[{"spans":[{"spanID":"0000000000000001","startTimeUnixNano":"1000","durationNanos":"5","attributes":` +
		attrs + `}],"matched":1}]`)
}

// requireAttributeDiff fails unless comparing a against b reports a
// field mismatch whose detail contains want.
func requireAttributeDiff(t *testing.T, a, b []byte, want string) {
	t.Helper()
	d, err := Compare(a, b, "tempo", "cerberus", spanSetsOpts())
	if err != nil {
		t.Fatalf("Compare: %v", err)
	}
	if d.Equal {
		t.Fatalf("Compare = Equal; want a diff containing %q", want)
	}
	for _, r := range d.Reasons {
		if r.Kind == reasonKindFieldMismatch && strings.Contains(r.Detail, want) {
			return
		}
	}
	t.Fatalf("Compare reasons = %+v; want a field mismatch containing %q", d.Reasons, want)
}

// requireEqual fails unless comparing a against b reports no difference.
func requireEqual(t *testing.T, a, b []byte) {
	t.Helper()
	d, err := Compare(a, b, "tempo", "cerberus", spanSetsOpts())
	if err != nil {
		t.Fatalf("Compare: %v", err)
	}
	if !d.Equal {
		t.Fatalf("Compare reasons = %+v; want Equal", d.Reasons)
	}
}

func TestCompare_SpanAttributes(t *testing.T) {
	t.Parallel()
	tempo := spanWithAttributes(`[{"key":"http.status_code","value":{"intValue":"200"}},{"key":"status","value":{"stringValue":"error"}}]`)

	t.Run("same attributes in another order", func(t *testing.T) {
		t.Parallel()
		requireEqual(t, tempo, spanWithAttributes(
			`[{"key":"status","value":{"stringValue":"error"}},{"key":"http.status_code","value":{"intValue":"200"}}]`,
		))
	})
	t.Run("wrong value", func(t *testing.T) {
		t.Parallel()
		requireAttributeDiff(t, tempo, spanWithAttributes(
			`[{"key":"http.status_code","value":{"intValue":"500"}},{"key":"status","value":{"stringValue":"error"}}]`,
		),
			`attribute "http.status_code" tempo=[{"intValue":"200"}] vs cerberus=[{"intValue":"500"}]`)
	})
	t.Run("same text under another type", func(t *testing.T) {
		t.Parallel()
		requireAttributeDiff(t, tempo, spanWithAttributes(
			`[{"key":"http.status_code","value":{"stringValue":"200"}},{"key":"status","value":{"stringValue":"error"}}]`,
		),
			`attribute "http.status_code"`)
	})
	t.Run("int written as a JSON number", func(t *testing.T) {
		t.Parallel()
		requireAttributeDiff(t, tempo, spanWithAttributes(
			`[{"key":"http.status_code","value":{"intValue":200}},{"key":"status","value":{"stringValue":"error"}}]`,
		),
			`attribute "http.status_code"`)
	})
	t.Run("missing attribute", func(t *testing.T) {
		t.Parallel()
		requireAttributeDiff(t, tempo, spanWithAttributes(`[{"key":"status","value":{"stringValue":"error"}}]`),
			`attribute "http.status_code" tempo=[{"intValue":"200"}] vs cerberus=[]`)
	})
	t.Run("extra attribute", func(t *testing.T) {
		t.Parallel()
		requireAttributeDiff(t, tempo, spanWithAttributes(
			`[{"key":"http.status_code","value":{"intValue":"200"}},{"key":"status","value":{"stringValue":"error"}},{"key":"kind","value":{"stringValue":"server"}}]`,
		),
			`attribute "kind" tempo=[] vs cerberus=[{"stringValue":"server"}]`)
	})
	t.Run("repeated name is a multiset", func(t *testing.T) {
		t.Parallel()
		two := spanWithAttributes(`[{"key":"foo","value":{"stringValue":"a"}},{"key":"foo","value":{"stringValue":"b"}}]`)
		requireEqual(t, two, spanWithAttributes(`[{"key":"foo","value":{"stringValue":"b"}},{"key":"foo","value":{"stringValue":"a"}}]`))
		requireAttributeDiff(t, two, spanWithAttributes(`[{"key":"foo","value":{"stringValue":"a"}}]`), `attribute "foo"`)
	})
	t.Run("double within tolerance", func(t *testing.T) {
		t.Parallel()
		requireEqual(t, spanWithAttributes(`[{"key":"ratio","value":{"doubleValue":0.3}}]`),
			spanWithAttributes(`[{"key":"ratio","value":{"doubleValue":0.30000000000000004}}]`))
		requireAttributeDiff(t, spanWithAttributes(`[{"key":"ratio","value":{"doubleValue":0.3}}]`),
			spanWithAttributes(`[{"key":"ratio","value":{"doubleValue":0.4}}]`), `attribute "ratio"`)
	})
}

// TestCompare_SpanAttributesOnCappedSets: the spss cap decides which spans
// a backend keeps, never what a kept span carries, so a span both sides
// kept is compared even when the cap truncated the list.
func TestCompare_SpanAttributesOnCappedSets(t *testing.T) {
	t.Parallel()
	capped := func(value string) []byte {
		return searchBody(`[{"spans":[{"spanID":"0000000000000001","startTimeUnixNano":"1000","attributes":[{"key":"k","value":{"stringValue":"` +
			value + `"}}]}],"matched":4}]`)
	}
	requireEqual(t, capped("v"), capped("v"))
	requireAttributeDiff(t, capped("v"), capped("w"), `attribute "k"`)
}

func TestCompare_SpanSetAttributes(t *testing.T) {
	t.Parallel()
	set := func(spanID, attrs string) string {
		return `{"spans":[{"spanID":"` + spanID + `","startTimeUnixNano":"1000"}],"matched":1,"attributes":` + attrs + `}`
	}
	server := set("0000000000000001", `[{"key":"by(kind)","value":{"stringValue":"server"}},{"key":"count()","value":{"intValue":"1"}}]`)
	client := set("0000000000000002", `[{"key":"by(kind)","value":{"stringValue":"client"}},{"key":"count()","value":{"intValue":"1"}}]`)
	tempo := searchBody(`[` + server + `,` + client + `]`)

	t.Run("spansets in another order align by identity", func(t *testing.T) {
		t.Parallel()
		requireEqual(t, tempo, searchBody(`[`+client+`,`+server+`]`))
	})
	t.Run("wrong aggregate value", func(t *testing.T) {
		t.Parallel()
		wrong := set("0000000000000001", `[{"key":"by(kind)","value":{"stringValue":"server"}},{"key":"count()","value":{"intValue":"2"}}]`)
		requireAttributeDiff(t, tempo, searchBody(`[`+wrong+`,`+client+`]`),
			`spanset ["by(kind)"={"stringValue":"server"}]: attributes tempo=`)
	})
	t.Run("attributes in another order", func(t *testing.T) {
		t.Parallel()
		swapped := set("0000000000000001", `[{"key":"count()","value":{"intValue":"1"}},{"key":"by(kind)","value":{"stringValue":"server"}}]`)
		requireAttributeDiff(t, tempo, searchBody(`[`+swapped+`,`+client+`]`), `attributes tempo=`)
	})
	t.Run("aggregate typed differently", func(t *testing.T) {
		t.Parallel()
		retyped := set("0000000000000001", `[{"key":"by(kind)","value":{"stringValue":"server"}},{"key":"count()","value":{"doubleValue":1}}]`)
		requireAttributeDiff(t, tempo, searchBody(`[`+retyped+`,`+client+`]`), `attributes tempo=`)
	})
	t.Run("missing spanset identity", func(t *testing.T) {
		t.Parallel()
		other := set("0000000000000002", `[{"key":"by(kind)","value":{"stringValue":"internal"}},{"key":"count()","value":{"intValue":"1"}}]`)
		requireAttributeDiff(t, tempo, searchBody(`[`+server+`,`+other+`]`),
			`spanset ["by(kind)"={"stringValue":"client"}]: tempo=1 spansets vs cerberus=0 spansets`)
	})
	t.Run("attributes absent on one side", func(t *testing.T) {
		t.Parallel()
		bare := searchBody(`[` + set("0000000000000001", `[]`) + `]`)
		counted := searchBody(`[` + set("0000000000000001", `[{"key":"count()","value":{"intValue":"1"}}]`) + `]`)
		requireAttributeDiff(t, counted, bare, `spanset (no by() identity): attributes tempo=["count()"={"intValue":"1"}] vs cerberus=[]`)
	})
}

// TestAttributesFromProto pins the gRPC side to the proto3 JSON spelling
// reference Tempo's HTTP API writes, so both transports feed the
// comparator the same AttributeJSON values.
func TestAttributesFromProto(t *testing.T) {
	t.Parallel()
	got, err := attributesFromProto([]*v1.KeyValue{
		{Key: "s", Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: "x"}}},
		{Key: "i", Value: &v1.AnyValue{Value: &v1.AnyValue_IntValue{IntValue: 200}}},
		{Key: "d", Value: &v1.AnyValue{Value: &v1.AnyValue_DoubleValue{DoubleValue: 1.5}}},
		{Key: "b", Value: &v1.AnyValue{Value: &v1.AnyValue_BoolValue{BoolValue: false}}},
		{Key: "a", Value: &v1.AnyValue{Value: &v1.AnyValue_ArrayValue{ArrayValue: &v1.ArrayValue{
			Values: []*v1.AnyValue{{Value: &v1.AnyValue_IntValue{IntValue: 1}}},
		}}}},
		nil,
	})
	if err != nil {
		t.Fatalf("attributesFromProto: %v", err)
	}
	want := []string{
		`"s"={"stringValue":"x"}`,
		`"i"={"intValue":"200"}`,
		`"d"={"doubleValue":1.5}`,
		`"b"={"boolValue":false}`,
		`"a"={"arrayValue":{"values":[{"intValue":"1"}]}}`,
	}
	if rendered := renderAttributes(got); rendered != "["+strings.Join(want, ", ")+"]" {
		t.Fatalf("attributesFromProto = %s; want [%s]", rendered, strings.Join(want, ", "))
	}
}

// TestGRPCSearchAttributeDiff runs a gRPC-converted pair through the
// comparator: a wrong span attribute and a wrong spanset attribute each
// surface as a diff.
func TestGRPCSearchAttributeDiff(t *testing.T) {
	t.Parallel()
	body := func(spanStatus string, count int64) []byte {
		summary := mustTraceSummaryFromProto(t, &tempopb.TraceSearchMetadata{
			TraceID: "abc",
			SpanSets: []*tempopb.SpanSet{{
				Matched: 1,
				Spans: []*tempopb.Span{{
					SpanID:            "0000000000000001",
					StartTimeUnixNano: 1000,
					Attributes: []*v1.KeyValue{
						{Key: "status", Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: spanStatus}}},
					},
				}},
				Attributes: []*v1.KeyValue{
					{Key: "count()", Value: &v1.AnyValue{Value: &v1.AnyValue_IntValue{IntValue: count}}},
				},
			}},
		})
		out, err := json.Marshal(SearchResponse{Traces: []TraceSummary{summary}})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return out
	}
	requireEqual(t, body("error", 1), body("error", 1))
	requireAttributeDiff(t, body("error", 1), body("ok", 1), `attribute "status"`)
	requireAttributeDiff(t, body("error", 1), body("error", 2), `attributes tempo=["count()"={"intValue":"1"}] vs cerberus=["count()"={"intValue":"2"}]`)
}

// TestCompare_SpanSetMembership: a span filed under the wrong by() group
// diffs even though the trace's matched total and span union agree.
func TestCompare_SpanSetMembership(t *testing.T) {
	t.Parallel()
	group := func(kind, spans string, matched int) string {
		return `{"spans":[` + spans + `],"matched":` + strconv.Itoa(matched) +
			`,"attributes":[{"key":"by(kind)","value":{"stringValue":"` + kind + `"}}]}`
	}
	s1 := `{"spanID":"0000000000000001","startTimeUnixNano":"1000"}`
	s2 := `{"spanID":"0000000000000002","startTimeUnixNano":"1000"}`
	s3 := `{"spanID":"0000000000000003","startTimeUnixNano":"1000"}`
	tempo := searchBody(`[` + group("server", s1, 1) + `,` + group("client", s2+`,`+s3, 2) + `]`)

	requireEqual(t, tempo, searchBody(`[`+group("client", s3+`,`+s2, 2)+`,`+group("server", s1, 1)+`]`))
	requireAttributeDiff(t, tempo, searchBody(`[`+group("server", s1+`,`+s2, 2)+`,`+group("client", s3, 1)+`]`),
		`spanset ["by(kind)"={"stringValue":"server"}]: matched tempo=1 vs cerberus=2`)
	requireAttributeDiff(t, tempo, searchBody(`[`+group("server", s2, 1)+`,`+group("client", s1+`,`+s3, 2)+`]`),
		`spanset ["by(kind)"={"stringValue":"server"}]: spans only in tempo=[0000000000000001], only in cerberus=[0000000000000002]`)
}

// TestCompare_CappedSpanFields: a span both sides kept under the spss cap
// is compared field by field, like an uncapped one.
func TestCompare_CappedSpanFields(t *testing.T) {
	t.Parallel()
	capped := func(name string) []byte {
		return searchBody(`[{"spans":[{"spanID":"0000000000000001","name":"` + name + `","startTimeUnixNano":"1000"}],"matched":4}]`)
	}
	requireEqual(t, capped("GET /"), capped("GET /"))
	requireAttributeDiff(t, capped("GET /"), capped("POST /"), `name tempo="GET /" vs cerberus="POST /"`)
}
