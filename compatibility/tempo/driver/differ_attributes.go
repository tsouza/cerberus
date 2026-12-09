// Span and spanset attribute comparison for the /api/search spanSets diff.
//
// Reference Tempo builds both lists in traceql.asTraceSearchMetadata:
//
//   - a span's attributes come from ranging over the span's attribute map,
//     so their order is Go map order and carries no meaning; the same name
//     can appear twice (`span.foo` and `resource.foo` both render as key
//     `foo`). They are compared keyed by name, each name's values as a
//     multiset.
//   - a spanset's attributes are appended in pipeline-stage order (one per
//     by() and spanset aggregate stage), so their order is part of the
//     answer. They are compared positionally: name, then typed value.
//
// Spansets of one trace are aligned the way Tempo's own combiner
// (traceql.MetadataCombiner, spansetID) identifies them: by the attributes
// whose key starts with "by". Tempo never returns two spansets with the
// same identity for one trace, and the order of a trace's spansets is the
// order shards answered in, so position across spansets is not compared.
// When a trace has more than one spanset, each aligned pair also compares
// its own matched total and, when neither side was capped, its spanID set,
// so a span filed under the wrong by() group diffs even though the trace's
// totals agree.
//
// A value is compared as the AnyValue object proto3 JSON renders, after
// canonicalizeJSON: the AnyValue field name is the value's type, so a
// string "200" and an intValue "200" differ. Only a doubleValue on both
// sides goes through the numeric tolerance every other float in this
// differ uses.

package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// spansetIdentityKeyPrefix is the key prefix that makes a spanset
// attribute part of the spanset's identity, as reference Tempo's
// combiner (pkg/traceql/combine.go, spansetID) defines it: the by()
// stages name their attribute `by(<attribute>)`.
const spansetIdentityKeyPrefix = "by"

// doubleValueField is the AnyValue field proto3 JSON writes a double under.
const doubleValueField = "doubleValue"

// compareSpanAttributes diffs the attributes of one span both sides kept.
func compareSpanAttributes(key, spanID string, a, b SpanJSON, aLabel, bLabel string, opts DiffOptions) []DiffReason {
	aByName := attributesByName(a.Attributes)
	bByName := attributesByName(b.Attributes)
	names := make([]string, 0, len(aByName)+len(bByName))
	for name := range aByName {
		names = append(names, name)
	}
	for name := range bByName {
		if _, ok := aByName[name]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var reasons []DiffReason
	for _, name := range names {
		av, bv := aByName[name], bByName[name]
		if attributeValuesEqual(av, bv, opts) {
			continue
		}
		reasons = append(reasons, DiffReason{
			Kind: reasonKindFieldMismatch,
			Detail: fmt.Sprintf("key %s span %s: attribute %q %s=%s vs %s=%s",
				key, spanID, name, aLabel, renderValues(av), bLabel, renderValues(bv)),
		})
	}
	return reasons
}

// attributesByName groups attribute values by key, each group sorted by
// its canonical rendering so two multisets compare element by element.
func attributesByName(attrs []AttributeJSON) map[string][]string {
	out := make(map[string][]string, len(attrs))
	for _, kv := range attrs {
		out[kv.Key] = append(out[kv.Key], canonicalValue(kv.Value))
	}
	for _, vs := range out {
		sort.Strings(vs)
	}
	return out
}

// compareSpanSetsByIdentity diffs the spansets of two same-TraceID
// summaries, aligned by their by() identity: their attributes always, and
// their membership when either side split the trace into several spansets.
// Spanset presence itself is compareSpanSets' concern, so a trace with no
// spansets on either side is left to it; so is membership of a trace's
// single spanset, which the trace-wide comparison already covers.
func compareSpanSetsByIdentity(key string, a, b TraceSummary, aLabel, bLabel string, opts DiffOptions) []DiffReason {
	aSets, bSets := spanSetsOf(a), spanSetsOf(b)
	if len(aSets) == 0 || len(bSets) == 0 {
		return nil
	}
	compareMembership := len(aSets) > 1 || len(bSets) > 1
	aByID := spanSetsByIdentity(aSets)
	bByID := spanSetsByIdentity(bSets)
	ids := make([]string, 0, len(aByID)+len(bByID))
	for id := range aByID {
		ids = append(ids, id)
	}
	for id := range bByID {
		if _, ok := aByID[id]; !ok {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var reasons []DiffReason
	for _, id := range ids {
		as, bs := aByID[id], bByID[id]
		if len(as) != len(bs) {
			reasons = append(reasons, DiffReason{
				Kind: reasonKindFieldMismatch,
				Detail: fmt.Sprintf("key %s: spanset %s: %s=%d spansets vs %s=%d spansets",
					key, describeIdentity(id), aLabel, len(as), bLabel, len(bs)),
			})
			continue
		}
		for i := range as {
			if !spanSetAttributesEqual(as[i].Attributes, bs[i].Attributes, opts) {
				reasons = append(reasons, DiffReason{
					Kind: reasonKindFieldMismatch,
					Detail: fmt.Sprintf("key %s: spanset %s: attributes %s=%s vs %s=%s",
						key, describeIdentity(id), aLabel, renderAttributes(as[i].Attributes),
						bLabel, renderAttributes(bs[i].Attributes)),
				})
			}
			if compareMembership {
				reasons = append(reasons, compareSpanSetMembership(key, describeIdentity(id), as[i], bs[i], aLabel, bLabel)...)
			}
		}
	}
	return reasons
}

// compareSpanSetMembership diffs which spans one aligned pair of spansets
// holds: the matched totals, and the spanID sets when neither side was
// capped (a capped side kept an unspecified subset).
func compareSpanSetMembership(key, identity string, a, b SpanSetJSON, aLabel, bLabel string) []DiffReason {
	var reasons []DiffReason
	aMatched, bMatched := spanSetMatched(a), spanSetMatched(b)
	if aMatched != bMatched {
		reasons = append(reasons, DiffReason{
			Kind: reasonKindFieldMismatch,
			Detail: fmt.Sprintf("key %s: spanset %s: matched %s=%d vs %s=%d",
				key, identity, aLabel, aMatched, bLabel, bMatched),
		})
	}
	if len(a.Spans) < aMatched || len(b.Spans) < bMatched {
		return reasons
	}
	onlyA, _, onlyB := splitSpanIDs(spansByID(a.Spans), spansByID(b.Spans))
	if len(onlyA) > 0 || len(onlyB) > 0 {
		reasons = append(reasons, DiffReason{
			Kind: reasonKindFieldMismatch,
			Detail: fmt.Sprintf("key %s: spanset %s: spans only in %s=%v, only in %s=%v",
				key, identity, aLabel, onlyA, bLabel, onlyB),
		})
	}
	return reasons
}

// spanSetsByIdentity groups a trace's spansets by spansetIdentity, keeping
// each group in response order.
func spanSetsByIdentity(sets []SpanSetJSON) map[string][]SpanSetJSON {
	out := make(map[string][]SpanSetJSON, len(sets))
	for _, s := range sets {
		id := spansetIdentity(s.Attributes)
		out[id] = append(out[id], s)
	}
	return out
}

// spansetIdentity renders the identity attributes of a spanset — those
// whose key starts with spansetIdentityKeyPrefix — in response order.
func spansetIdentity(attrs []AttributeJSON) string {
	var identity []AttributeJSON
	for _, kv := range attrs {
		if strings.HasPrefix(kv.Key, spansetIdentityKeyPrefix) {
			identity = append(identity, kv)
		}
	}
	return renderAttributes(identity)
}

// describeIdentity names a spanset identity in a diff reason; the empty
// identity is the spanset of a query with no by() stage.
func describeIdentity(id string) string {
	if id == renderAttributes(nil) {
		return "(no by() identity)"
	}
	return id
}

// spanSetAttributesEqual compares two spanset attribute lists by
// position: same length, and at each position the same name and value.
func spanSetAttributesEqual(a, b []AttributeJSON, opts DiffOptions) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Key != b[i].Key || !attributeValueEqual(canonicalValue(a[i].Value), canonicalValue(b[i].Value), opts) {
			return false
		}
	}
	return true
}

// attributeValuesEqual compares two sorted multisets of canonical values.
func attributeValuesEqual(a, b []string, opts DiffOptions) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !attributeValueEqual(a[i], b[i], opts) {
			return false
		}
	}
	return true
}

// attributeValueEqual compares two canonical AnyValue renderings: equal
// text, or a doubleValue on both sides within the differ's tolerance.
func attributeValueEqual(a, b string, opts DiffOptions) bool {
	if a == b {
		return true
	}
	af, aOK := doubleValueOf(a)
	bf, bOK := doubleValueOf(b)
	return aOK && bOK && valuesClose(af, bf, opts)
}

// doubleValueOf returns the number an AnyValue rendering carries when it
// is a doubleValue written as a JSON number.
func doubleValueOf(canonical string) (float64, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(canonical), &fields); err != nil || len(fields) != 1 {
		return 0, false
	}
	raw, ok := fields[doubleValueField]
	if !ok {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return 0, false
	}
	return f, true
}

// canonicalValue renders an AnyValue object with sorted keys and
// whitespace removed. A value that is not valid JSON renders verbatim, so
// it still differs from any well-formed value.
func canonicalValue(raw json.RawMessage) string {
	canonical, err := canonicalizeJSON(raw)
	if err != nil {
		return string(raw)
	}
	return string(canonical)
}

// renderAttributes renders an ordered attribute list for a diff reason.
func renderAttributes(attrs []AttributeJSON) string {
	parts := make([]string, 0, len(attrs))
	for _, kv := range attrs {
		parts = append(parts, fmt.Sprintf("%q=%s", kv.Key, canonicalValue(kv.Value)))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// renderValues renders one name's multiset of canonical values for a
// diff reason.
func renderValues(values []string) string {
	return "[" + strings.Join(values, ", ") + "]"
}
