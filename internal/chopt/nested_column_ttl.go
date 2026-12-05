package chopt

import "strings"

// NestedColumnTTLDefect names the upstream fix that makes a column TTL on one
// subcolumn of a Nested column safe for its siblings.
//
// The subcolumns of a Nested column (`n.a`, `n.b`, …) share one array-sizes
// stream (`n.size0`) in a Wide part. Before the fix, a column TTL that expired
// `n.a` replaced its value with an empty array, and the part writer stored
// those empty sizes in the shared stream: every sibling of the expired rows
// lost its elements, and a row that had not expired could read elements
// shifted in from an expired one. A Compact part did not show the corruption.
// With the fix, an expired subcolumn becomes an array of its type's default
// with the same length, so every sibling keeps its values.
const NestedColumnTTLDefect = "ClickHouse#129438"

// The first released build of each release line that carries the
// NestedColumnTTLDefect fix, each verified on its published
// clickhouse/clickhouse-server tag together with the tag just before it.
// Every line from 26.12 on carries the fix from its first build; 26.4–26.7
// and every line before 26.3 never received it.
var (
	nestedColumnTTLFixed263  = Version{Major: 26, Minor: 3, Patch: 72, Build: 6}
	nestedColumnTTLFixed268  = Version{Major: 26, Minor: 8, Patch: 48, Build: 11}
	nestedColumnTTLFixed269  = Version{Major: 26, Minor: 9, Patch: 40, Build: 9}
	nestedColumnTTLFixed2610 = Version{Major: 26, Minor: 10, Patch: 12, Build: 13}
	nestedColumnTTLFixed2611 = Version{Major: 26, Minor: 11, Patch: 2, Build: 4}
	nestedColumnTTLFixedLine = Version{Major: 26, Minor: 12}
)

// nestedColumnTTLUnsafeBuilds are the builds that lack the
// NestedColumnTTLDefect fix, in the BuildRange form a Feature's UnsafeBuilds
// use and judged the same way (rangesContaining), so a Vendor build is
// judged by its release line. Each range runs from the first build after the
// previous fixed line up to the line's first fixed build, so a line with no
// backport (26.4–26.7) sits inside the range of the next line that has one.
var nestedColumnTTLUnsafeBuilds = []BuildRange{
	{Until: nestedColumnTTLFixed263, Defect: NestedColumnTTLDefect},
	{From: Version{Major: 26, Minor: 4}, Until: nestedColumnTTLFixed268, Defect: NestedColumnTTLDefect},
	{From: Version{Major: 26, Minor: 9}, Until: nestedColumnTTLFixed269, Defect: NestedColumnTTLDefect},
	{From: Version{Major: 26, Minor: 10}, Until: nestedColumnTTLFixed2610, Defect: NestedColumnTTLDefect},
	{From: Version{Major: 26, Minor: 11}, Until: nestedColumnTTLFixed2611, Defect: NestedColumnTTLDefect},
}

// NestedColumnTTLSafe reports whether server keeps the sibling subcolumns of
// a Nested column intact when a column TTL expires one of them.
func NestedColumnTTLSafe(server Version) bool {
	return len(rangesContaining(nestedColumnTTLUnsafeBuilds, server)) == 0
}

// Fleet is the builds of the ClickHouse servers a deployment's statements can
// land on, as the fleet probe last read them, and whether that read reached
// every server it knows of. A Fleet that is not Complete may be missing the
// one server that decides a build-dependent question.
type Fleet struct {
	Versions []Version
	Complete bool
}

// NestedColumnTTLUnsafeBuild returns the first build of fleet that lacks the
// NestedColumnTTLDefect fix. The fix is not monotone in the version — 26.3
// carries it from 26.3.72.6, 26.4–26.7 never do — so every build is judged,
// not the fleet's lowest.
func NestedColumnTTLUnsafeBuild(fleet []Version) (Version, bool) {
	for _, v := range fleet {
		if !NestedColumnTTLSafe(v) {
			return v, true
		}
	}
	return Version{}, false
}

// NestedColumnTTLFixedVersions renders the builds that carry the
// NestedColumnTTLDefect fix, for an operator-facing refusal:
// "26.3.72.6+, 26.8.48.11+, …, or any 26.12+ build".
func NestedColumnTTLFixedVersions() string {
	fixed := make([]string, 0, len(nestedColumnTTLUnsafeBuilds))
	for _, r := range nestedColumnTTLUnsafeBuilds {
		fixed = append(fixed, r.Until.String()+"+")
	}
	return strings.Join(fixed, ", ") + ", or any " + nestedColumnTTLFixedLine.String() + "+ build"
}

// NestedColumnTTLUnsafeReason tells an operator why server, a build
// NestedColumnTTLSafe rejected, cannot take the traces Events/Links column
// TTL. The schema apply and the boot requirements check both refuse with it.
func NestedColumnTTLUnsafeReason(server Version) string {
	return buildSubject(server) + " lacks the Nested column TTL fix (" + NestedColumnTTLDefect +
		"; fixed in " + NestedColumnTTLFixedVersions() + "), and a column TTL on Events.Attributes / " +
		"Links.Attributes there wipes or shifts the other Events.* / Links.* subcolumns of the spans it expires"
}
