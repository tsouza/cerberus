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

// TestVectorJoinOfAJoin pins which operands of a join are aggregated: every
// one, but a join on the full label set over sides that each hold a label set
// once, whose rows are already one a label set.
func TestVectorJoinOfAJoin(t *testing.T) {
	t.Parallel()
	const perSide = "AS `_join_MetricName`, "
	onJob := chplan.VectorMatch{On: true, Labels: []string{"job"}}
	leftVaries := chplan.VectorMatch{Names: chplan.MatchNames{Wire: &chplan.ColumnRef{Name: "MetricName"}, LeftVaries: true}}
	join := func(left chplan.Node, card chplan.VectorCard, match chplan.VectorMatch, stepAligned bool) *chplan.VectorJoin {
		return &chplan.VectorJoin{
			Left: left, Right: joinDecisionOperand(), Op: chplan.OpAdd, Card: card, Match: match, StepAligned: stepAligned,
			MetricNameColumn: "MetricName", AttributesColumn: "Attributes", TimestampColumn: "TimeUnix", ValueColumn: "Value",
		}
	}
	cases := []struct {
		name         string
		inner, outer *chplan.VectorJoin
		want         int
	}{
		{"both on the full label set", join(joinDecisionOperand(), chplan.CardOneToOne, chplan.VectorMatch{}, false), join(nil, chplan.CardOneToOne, chplan.VectorMatch{}, false), 3},
		{"both step-aligned", join(joinDecisionOperand(), chplan.CardOneToOne, chplan.VectorMatch{}, true), join(nil, chplan.CardOneToOne, chplan.VectorMatch{}, true), 3},
		{"the inner join on a label", join(joinDecisionOperand(), chplan.CardOneToOne, onJob, false), join(nil, chplan.CardOneToOne, chplan.VectorMatch{}, false), 4},
		{"the inner join is a group_left", join(joinDecisionOperand(), chplan.CardManyToOne, onJob, false), join(nil, chplan.CardOneToOne, chplan.VectorMatch{}, false), 4},
		{"the inner join's names vary", join(joinDecisionOperand(), chplan.CardOneToOne, leftVaries, false), join(nil, chplan.CardOneToOne, chplan.VectorMatch{}, false), 4},
		{"only the outer join is step-aligned", join(joinDecisionOperand(), chplan.CardOneToOne, chplan.VectorMatch{}, false), join(nil, chplan.CardOneToOne, chplan.VectorMatch{}, true), 4},
		{"the outer join on a label", join(joinDecisionOperand(), chplan.CardOneToOne, chplan.VectorMatch{}, false), join(nil, chplan.CardOneToOne, onJob, false), 4},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			outer := *c.outer
			outer.Left = c.inner
			sql, _, err := Emit(context.Background(), &outer)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(sql, perSide); got != c.want {
				t.Errorf("%d operands aggregated, want %d; SQL:\n%s", got, c.want, sql)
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

// TestManyCollisionShortcut pins when a collision check lets the rows that
// carry no include label skip the result-identity work: only with an
// include label to test for, and not where the result drops the names
// the side's series differ in.
func TestManyCollisionShortcut(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		collision manyCollision
		varies    bool
		want      bool
	}{
		{"an include label over one name", manyCollision{include: []string{"extra"}}, false, true},
		{"an include label, the result keeping varying names", manyCollision{include: []string{"extra"}, nameInIdentity: true}, true, true},
		{"an include label, the result dropping varying names", manyCollision{include: []string{"extra"}}, true, false},
		{"no include label", manyCollision{}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			names := joinSideNames{varies: c.varies}
			if c.varies {
				names.wire = Col("WireName")
			}
			if got := c.collision.shortcut(names); got != c.want {
				t.Errorf("shortcut = %v, want %v", got, c.want)
			}
			// Without the shortcut, the group key drops the include labels
			// from every row; with it, only from the rows carrying one.
			key := renderFrag(c.collision.reducedLabelsFrag("Attributes", names))
			if split := strings.Contains(key, "mapContains("); split != c.want {
				t.Errorf("reducedLabelsFrag = %s: splits the rows by include label = %v, want %v", key, split, c.want)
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
	cases := []struct {
		name       string
		card       chplan.VectorCard
		include    []string
		manyVaries bool
		dropsName  bool
		want       *want
	}{
		{"one-to-one has no many side", chplan.CardOneToOne, []string{"a"}, true, false, nil},
		{"no include label over one name", chplan.CardManyToOne, nil, false, false, nil},
		{"no include label, the result keeping varying names", chplan.CardManyToOne, nil, true, false, nil},
		{"no include label, the result dropping varying names", chplan.CardManyToOne, nil, true, true, &want{[]string{}, false}},
		{"an include label over one name", chplan.CardManyToOne, []string{"a"}, false, false, &want{[]string{"a"}, false}},
		{"an include label, the result keeping varying names", chplan.CardManyToOne, []string{"a"}, true, false, &want{[]string{"a"}, true}},
		{"an include label, the result dropping varying names", chplan.CardManyToOne, []string{"a"}, true, true, &want{[]string{"a"}, false}},
		{"group_right, the result keeping varying names", chplan.CardOneToMany, []string{"a"}, true, false, &want{[]string{"a"}, true}},
		{"a __name__ include overwrites varying names", chplan.CardManyToOne, []string{metricNameLabel}, true, false, &want{[]string{}, false}},
		{"a __name__ include beside a label", chplan.CardManyToOne, []string{metricNameLabel, "a"}, true, false, &want{[]string{"a"}, false}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := newManyCollision(c.card, c.include, c.manyVaries, c.dropsName)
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
	collision := newManyCollision(chplan.CardManyToOne, []string{"extra"}, false, false)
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
			want = renderFrag(As(collision.attrsFrag(attrsCol), joinAlias(col)))
		}
		if !strings.Contains(sql, want) {
			t.Errorf("the side does not select %s as %s; sql=%s", col, want, sql)
		}
	}
	if plain := renderFrag(As(Call("any", Col(attrsCol)), joinAlias(attrsCol))); strings.Contains(sql, plain) {
		t.Errorf("the label-set column reads %s, not the collision check's representative label set; sql=%s", plain, sql)
	}
}
