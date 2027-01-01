package chsql

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// TestJoinGuardRoles pins every guard-role decision: the "one" operand is
// Left under group_right and Right otherwise; a roleOne "one" side pairs
// its duplicated groups through the ON clause (guardOne beside guardOther);
// a join whose only counting side is the other one (one-to-one's Left whose
// names vary) publishes both counts alone (guardCount); a join with no
// counting side has no guard.
func TestJoinGuardRoles(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                string
		left, right         sideRole
		card                chplan.VectorCard
		wantLeft, wantRight joinGuardRole
	}{
		{"one-to-one, both sides collapse", roleOne, roleOne, chplan.CardOneToOne, guardOther, guardOne},
		{"group_left, Right is the one side", roleMany, roleOne, chplan.CardManyToOne, guardOther, guardOne},
		{"group_left under a collision", roleOne, roleOne, chplan.CardManyToOne, guardOther, guardOne},
		{"group_right, Left is the one side", roleOne, roleMany, chplan.CardOneToMany, guardOne, guardOther},
		{"group_right under a collision", roleOne, roleOne, chplan.CardOneToMany, guardOne, guardOther},
		{"one-to-one, only Left counts", roleOne, roleMany, chplan.CardOneToOne, guardCount, guardCount},
		{"one-to-one, no side counts", roleMany, roleMany, chplan.CardOneToOne, guardNone, guardNone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			gotLeft, gotRight := joinGuardRoles(c.left, c.right, c.card)
			if gotLeft != c.wantLeft || gotRight != c.wantRight {
				t.Errorf("joinGuardRoles(%v, %v, %v) = (%v, %v), want (%v, %v)",
					c.left, c.right, c.card, gotLeft, gotRight, c.wantLeft, c.wantRight)
			}
		})
	}
}

// TestUnpairedGuard pins the join a VectorJoin that refuses unpaired
// duplicates emits: the outer join that keeps the "one" operand, matched on
// the label match alone, whose guard drops the rows nothing pairs with. The
// same join without the flag is an INNER JOIN pairing duplicated groups, and
// the flag changes nothing in a join whose "one" side cannot hold one.
func TestUnpairedGuard(t *testing.T) {
	t.Parallel()
	const (
		leftKept  = "LEFT JOIN"
		rightKept = "RIGHT JOIN"
		inner     = "INNER JOIN"
	)
	onJob := chplan.VectorMatch{On: true, Labels: []string{"job"}}
	onNothing := chplan.VectorMatch{On: true}
	cases := []struct {
		name     string
		card     chplan.VectorCard
		match    chplan.VectorMatch
		wantJoin string
		wantOn   string
		wantWhen string
	}{
		{
			"one-to-one keeps the right operand", chplan.CardOneToOne, onJob, rightKept,
			"ON L.`Attributes`[?] = R.`Attributes`[?] WHERE",
			"throwIf(ifNull(L.`_join_n`, 0) + throwIf(R.`_join_n` > 1, '" + chplan.ManyToManyMatchMessage + "') > 1, '" +
				chplan.MultipleMatchesMessage + "') < ifNull(L.`_join_n`, 0)",
		},
		{
			"group_left keeps the right operand", chplan.CardManyToOne, onNothing, rightKept,
			"ON L.`_join_mark` = R.`_join_one` WHERE",
			"throwIf(ifNull(L.`_join_n`, 0) + throwIf(R.`_join_n` > 1, '" + chplan.ManyToManyMatchMessage + "') > 1, '" +
				chplan.GroupingLabelsMessage + "') < ifNull(L.`_join_n`, 0)",
		},
		{
			"group_right keeps the left operand", chplan.CardOneToMany, onNothing, leftKept,
			"ON R.`_join_mark` = L.`_join_one` WHERE",
			"throwIf(ifNull(R.`_join_n`, 0) + throwIf(L.`_join_n` > 1, '" + chplan.ManyToManyMatchLeftMessage + "') > 1, '" +
				chplan.GroupingLabelsMessage + "') < ifNull(R.`_join_n`, 0)",
		},
		{"default matching has no duplicate to refuse", chplan.CardOneToOne, chplan.VectorMatch{}, inner, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			join := &chplan.VectorJoin{
				Left: joinDecisionOperand(), Right: joinDecisionOperand(),
				Op: chplan.OpAdd, Card: c.card, Match: c.match,
				MetricNameColumn: "MetricName", AttributesColumn: "Attributes",
				TimestampColumn: "TimeUnix", ValueColumn: "Value",
			}
			paired, _, err := Emit(context.Background(), join)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(paired, inner) {
				t.Errorf("without the flag: want an %s; SQL:\n%s", inner, paired)
			}
			flagged := *join
			flagged.RefuseUnpairedDuplicates = true
			if join.Equal(&flagged) {
				t.Error("Equal ignores RefuseUnpairedDuplicates")
			}
			unpaired, _, err := Emit(context.Background(), &flagged)
			if err != nil {
				t.Fatal(err)
			}
			if c.wantJoin == inner {
				if unpaired != paired {
					t.Errorf("the flag changed the SQL:\n%s\nwithout it:\n%s", unpaired, paired)
				}
				return
			}
			for _, want := range []string{c.wantJoin, c.wantOn, c.wantWhen} {
				if !strings.Contains(unpaired, want) {
					t.Errorf("want %q in the SQL:\n%s", want, unpaired)
				}
			}
		})
	}
}

// joinDecisionCols are the sample columns of the plain operand the
// side-name tests read.
var joinDecisionCols = chplan.SampleColumns{MetricName: "MetricName", Attributes: "Attributes", Timestamp: "TimeUnix"}

// joinDecisionOperand is an operand of canonical shape: a scan publishing
// the metric name column.
func joinDecisionOperand() chplan.Node {
	return &chplan.Scan{Table: "t", Columns: []string{"MetricName", "Attributes", "TimeUnix", "Value"}}
}

// TestSideNames pins how each side of a join reads its metric names: the
// side whose series can differ in their name alone reads the lowering's
// wire expression and counts the name in its identity, the other side
// reads none, and an `on(__name__)` match with no wire expression reads
// the stored name column.
func TestSideNames(t *testing.T) {
	t.Parallel()
	wire := &chplan.ColumnRef{Name: "WireName"}
	leftVaries := chplan.VectorMatch{Names: chplan.MatchNames{Wire: wire, LeftVaries: true}}
	onName := chplan.VectorMatch{On: true, Labels: []string{metricNameLabel}}
	cases := []struct {
		name       string
		m          chplan.VectorMatch
		side       string
		wantWire   string
		wantVaries bool
	}{
		{"the varying side reads the wire name", leftVaries, "L", "`WireName`", true},
		{"the other side reads no name", leftVaries, "R", "", false},
		{"on(__name__) without a wire expression reads the stored name", onName, "R", "`MetricName`", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := sideNames(c.m, c.side, joinDecisionCols, joinDecisionOperand())
			if got.varies != c.wantVaries {
				t.Errorf("varies = %v, want %v", got.varies, c.wantVaries)
			}
			if c.wantWire == "" {
				if got.wire != nil {
					t.Errorf("wire = %q, want none", renderFrag(got.wire))
				}
				return
			}
			if got.wire == nil {
				t.Fatalf("wire = none, want %q", c.wantWire)
			}
			if rendered := renderFrag(got.wire); rendered != c.wantWire {
				t.Errorf("wire = %q, want %q", rendered, c.wantWire)
			}
		})
	}
}

// TestMatchKeyGroupFrags_OnName pins the GROUP BY keys of an
// `on(__name__, ...)` match: the wire name alone when it is the only
// listed label, and the wire name then the other listed labels' key
// otherwise.
func TestMatchKeyGroupFrags_OnName(t *testing.T) {
	t.Parallel()
	wire := Col("WireName")
	alone := matchKeyGroupFrags(chplan.VectorMatch{On: true, Labels: []string{metricNameLabel}}, "Attributes", wire)
	if len(alone) != 1 || renderFrag(alone[0]) != "`WireName`" {
		t.Errorf("on(__name__) keys = %v, want the wire name alone", renderFrags(alone))
	}
	withJob := matchKeyGroupFrags(chplan.VectorMatch{On: true, Labels: []string{metricNameLabel, "job"}}, "Attributes", wire)
	jobKey := renderFrag(matchKeyGroupExprFrag(chplan.VectorMatch{On: true, Labels: []string{"job"}}, "Attributes"))
	if got := renderFrags(withJob); !slices.Equal(got, []string{"`WireName`", jobKey}) {
		t.Errorf("on(__name__, job) keys = %v, want [`WireName` %s]", got, jobKey)
	}
}

// renderFrags renders each frag of fs.
func renderFrags(fs []Frag) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = renderFrag(f)
	}
	return out
}

// TestSideWireColumn pins an aggregating side's wire-name column: a GROUP
// BY key, read bare, on a roleOne side and on a side whose names vary, and
// any() of it on every other roleMany side.
func TestSideWireColumn(t *testing.T) {
	t.Parallel()
	wire := Col("WireName")
	cases := []struct {
		name   string
		role   sideRole
		varies bool
		want   string
	}{
		{"roleOne", roleOne, false, "`WireName` AS `_join_wire`"},
		{"roleMany whose names vary", roleMany, true, "`WireName` AS `_join_wire`"},
		{"roleMany reading one name", roleMany, false, "any(`WireName`) AS `_join_wire`"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := renderFrag(sideWireColumn(c.role, joinSideNames{wire: wire, varies: c.varies})); got != c.want {
				t.Errorf("sideWireColumn = %q, want %q", got, c.want)
			}
		})
	}
}

// TestManyCollisionKeys pins what a side under the collision check groups by
// and what it counts: the labels but the include labels, dropped only from the
// rows that carry one, and the include labels and varying names that tell the
// group's series apart.
func TestManyCollisionKeys(t *testing.T) {
	t.Parallel()
	const labels = "mapSort(`Attributes`)"
	wire := joinSideNames{varies: true, wire: Col("WireName")}
	cases := []struct {
		name      string
		collision manyCollision
		names     joinSideNames
		splits    bool
		wireKey   bool
		series    string
	}{
		{"an include label over one name", manyCollision{include: []string{"extra"}}, joinSideNames{}, true, false, "(mapContains(`Attributes`, ?), `Attributes`[?])"},
		{"an include label, the result keeping varying names", manyCollision{include: []string{"extra"}, nameInIdentity: true}, wire, true, true, "(`WireName`, mapContains(`Attributes`, ?), `Attributes`[?])"},
		{"no include label, the result dropping varying names", manyCollision{}, wire, false, false, "(`WireName`)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			keys := c.collision.groupFrags(chplan.VectorMatch{On: true, Labels: []string{"job"}}, "Attributes", c.names)
			key := renderFrag(keys[0])
			if split := strings.Contains(key, "mapContains("); split != c.splits {
				t.Errorf("group key %s: tests for an include label = %v, want %v", key, split, c.splits)
			}
			if !strings.Contains(key, labels) {
				t.Errorf("group key %s does not read a row without include labels whole (%s)", key, labels)
			}
			if got := len(keys) == 2; got != c.wireKey {
				t.Errorf("groups by the wire name = %v, want %v", got, c.wireKey)
			}
			if got := renderFrag(c.collision.seriesFrag("Attributes", c.names)); got != c.series {
				t.Errorf("seriesFrag = %s, want %s", got, c.series)
			}
		})
	}
}

// TestNewManyCollision pins which group_x joins carry the collision check
// and what it reads. A "many" series' result label set is its own labels,
// less its metric name where the result drops it, with each include label
// set from the "one" side, a `__name__` include overwriting the name. Two
// "many" series collide when they agree outside the include labels and,
// where it survives unchanged, the name; no check applies where some
// label outside those always tells them apart.
func TestNewManyCollision(t *testing.T) {
	t.Parallel()
	type want struct {
		include        []string
		nameInIdentity bool
	}
	onJob := chplan.VectorMatch{On: true, Labels: []string{"job"}}
	cases := []struct {
		name       string
		card       chplan.VectorCard
		match      chplan.VectorMatch
		include    []string
		manyVaries bool
		dropsName  bool
		want       *want
	}{
		{"one-to-one has no many side", chplan.CardOneToOne, onJob, []string{"a"}, true, false, nil},
		{"no include label over one name", chplan.CardManyToOne, onJob, nil, false, false, nil},
		{"no include label, the result keeping varying names", chplan.CardManyToOne, onJob, nil, true, false, nil},
		{"no include label, the result dropping varying names", chplan.CardManyToOne, onJob, nil, true, true, &want{[]string{}, false}},
		{"an include label over one name", chplan.CardManyToOne, onJob, []string{"a"}, false, false, &want{[]string{"a"}, false}},
		{"an include label, the result keeping varying names", chplan.CardManyToOne, onJob, []string{"a"}, true, false, &want{[]string{"a"}, true}},
		{"an include label, the result dropping varying names", chplan.CardManyToOne, onJob, []string{"a"}, true, true, &want{[]string{"a"}, false}},
		{"group_right, the result keeping varying names", chplan.CardOneToMany, onJob, []string{"a"}, true, false, &want{[]string{"a"}, true}},
		{"a __name__ include overwrites varying names", chplan.CardManyToOne, onJob, []string{metricNameLabel}, true, false, &want{[]string{}, false}},
		{"a __name__ include beside a label", chplan.CardManyToOne, onJob, []string{metricNameLabel, "a"}, true, false, &want{[]string{"a"}, false}},
		{"an include label the match key holds", chplan.CardManyToOne, chplan.VectorMatch{Labels: []string{"job"}}, []string{"a"}, false, false, nil},
		{"an ignored include label", chplan.CardManyToOne, chplan.VectorMatch{Labels: []string{"job", "a"}}, []string{"a"}, false, false, &want{[]string{"a"}, false}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := newManyCollision(c.card, c.match, c.include, c.manyVaries, c.dropsName)
			switch {
			case c.want == nil && got != nil:
				t.Errorf("newManyCollision = %+v, want no check", *got)
			case c.want != nil && got == nil:
				t.Errorf("newManyCollision = no check, want %+v", *c.want)
			case c.want != nil && (!slices.Equal(got.include, c.want.include) || got.nameInIdentity != c.want.nameInIdentity):
				t.Errorf("newManyCollision = %+v, want %+v", *got, *c.want)
			}
		})
	}
}

// TestHistogramFieldsJoinSideFrag_CollisionPicksTheLabelSet pins a
// histogram side aggregated by result identity: its label-set column is
// the collision check's representative label set, and every other field
// is any() of the field.
func TestHistogramFieldsJoinSideFrag_CollisionPicksTheLabelSet(t *testing.T) {
	t.Parallel()
	const attrsCol = "Attributes"
	j := &chplan.HistogramVectorJoin{MetricNameColumn: "MetricName", AttributesColumn: attrsCol, TimestampColumn: "TimeUnix"}
	cols := histogramVectorJoinFieldCols(j)
	collision := newManyCollision(chplan.CardManyToOne, chplan.VectorMatch{On: true, Labels: []string{"job"}}, []string{"extra"}, false, false)
	names := joinSideNames{}
	match := chplan.VectorMatch{On: true, Labels: []string{"job"}}
	frag, err := newEmitter(context.Background()).histogramFieldsJoinSideFrag(match, attrsCol, "TimeUnix", false, cols, joinDecisionOperand(), roleOne, guardNone, names, collision)
	if err != nil {
		t.Fatal(err)
	}
	sql := renderFrag(frag)
	for _, col := range cols {
		want := renderFrag(As(Call("any", Col(col)), joinAlias(col)))
		if col == attrsCol {
			want = renderFrag(As(collision.labelsFrag(attrsCol), joinAlias(col)))
		}
		if !strings.Contains(sql, want) {
			t.Errorf("the side does not select %s as %s; sql=%s", col, want, sql)
		}
	}
	if plain := renderFrag(As(Call("any", Col(attrsCol)), joinAlias(attrsCol))); strings.Contains(sql, plain) {
		t.Errorf("the label-set column reads %s, not the collision check's representative label set; sql=%s", plain, sql)
	}
}
