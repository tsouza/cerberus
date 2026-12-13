package chsql

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// TestManySideVaries pins which side's name variability a join's
// manyCollision reads: Right's under group_right, Left's otherwise.
func TestManySideVaries(t *testing.T) {
	names := chplan.MatchNames{LeftVaries: true}
	cases := []struct {
		card chplan.VectorCard
		want bool
	}{
		{chplan.CardOneToOne, true},
		{chplan.CardManyToOne, true},
		{chplan.CardOneToMany, false},
	}
	for _, c := range cases {
		if got := manySideVaries(names, c.card); got != c.want {
			t.Errorf("manySideVaries(LeftVaries, %v) = %v, want %v", c.card, got, c.want)
		}
	}
	if !manySideVaries(chplan.MatchNames{RightVaries: true}, chplan.CardOneToMany) {
		t.Error("manySideVaries(RightVaries, group_right) = false, want true")
	}
}

// TestHistogramJoinRoles_DefaultMatching pins the default-matching roles of
// both histogram joins: a side collapses to its match key only where its
// series can differ in their metric name alone.
func TestHistogramJoinRoles_DefaultMatching(t *testing.T) {
	names := chplan.MatchNames{LeftVaries: true}
	hl, hr := histogramVectorJoinRoles(&chplan.HistogramVectorJoin{
		Card:  chplan.CardOneToOne,
		Match: chplan.VectorMatch{Names: names},
	})
	if hl != roleOne || hr != roleMany {
		t.Errorf("histogramVectorJoinRoles = (%v, %v), want (roleOne, roleMany)", hl, hr)
	}
	fl, fr := histogramFloatVectorJoinRoles(&chplan.HistogramFloatVectorJoin{
		Card:  chplan.CardOneToOne,
		Match: chplan.VectorMatch{Names: names},
	})
	if fl != roleOne || fr != roleMany {
		t.Errorf("histogramFloatVectorJoinRoles = (%v, %v), want (roleOne, roleMany)", fl, fr)
	}
	ol, or := histogramVectorJoinRoles(&chplan.HistogramVectorJoin{
		Card:  chplan.CardOneToOne,
		Match: chplan.VectorMatch{On: true, Names: names},
	})
	if ol != roleOne || or != roleOne {
		t.Errorf("histogramVectorJoinRoles under on() = (%v, %v), want (roleOne, roleOne)", ol, or)
	}
}

// TestHistogramFloatVectorJoinGuardRoles pins that one-to-one's guard roles
// follow the syntactic operands: with the histogram written second
// (LeftIsRHS), Left is the syntactic right operand and so the "one" side.
func TestHistogramFloatVectorJoinGuardRoles(t *testing.T) {
	cases := []struct {
		name                string
		card                chplan.VectorCard
		leftIsRHS           bool
		wantLeft, wantRight joinGuardRole
	}{
		{"histogram first", chplan.CardOneToOne, false, guardOther, guardOne},
		{"histogram second", chplan.CardOneToOne, true, guardOne, guardOther},
		{"group_left ignores operand order", chplan.CardManyToOne, true, guardOther, guardOne},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			j := &chplan.HistogramFloatVectorJoin{Card: c.card, LeftIsRHS: c.leftIsRHS}
			gotLeft, gotRight := histogramFloatVectorJoinGuardRoles(j, roleOne, roleOne)
			if gotLeft != c.wantLeft || gotRight != c.wantRight {
				t.Errorf("guard roles = (%v, %v), want (%v, %v)", gotLeft, gotRight, c.wantLeft, c.wantRight)
			}
		})
	}
}
