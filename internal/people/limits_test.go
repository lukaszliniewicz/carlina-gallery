package people

import (
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

func TestWhoTakesAFace(t *testing.T) {
	limits := ofModel[media.SFace]
	alike := func(likenesses ...float64) []float64 { return likenesses }
	for name, test := range map[string]struct {
		candidates []candidate
		want       string
	}{
		"nobody is there": {nil, ""},
		"three confirmed faces are like it": {
			[]candidate{{ID: "Anna", Decided: true, Exemplars: 40, Likenesses: alike(0.7, 0.6, 0.49)}}, "Anna"},
		"only two confirmed faces are like it": {
			[]candidate{{ID: "Anna", Decided: true, Exemplars: 40, Likenesses: alike(0.9, 0.9, 0.47)}}, ""},
		"one confirmed face is nearly the same picture": {
			[]candidate{{ID: "Anna", Exemplars: 1, Likenesses: alike(0.95)}}, ""},
		"two people are nearly as close": {
			[]candidate{{ID: "Anna", Decided: true, Exemplars: 9, Likenesses: alike(0.7, 0.7, 0.7)}, {ID: "Ben", Decided: true, Exemplars: 9, Likenesses: alike(0.65, 0.65, 0.65)}}, ""},
		"a group is nearly as close as a person": {
			[]candidate{{ID: "Anna", Decided: true, Exemplars: 9, Likenesses: alike(0.7, 0.7, 0.7)}, {ID: "group", Exemplars: 9, Likenesses: alike(0.69)}}, ""},
		"the other one is further away": {
			[]candidate{{ID: "Anna", Decided: true, Exemplars: 9, Likenesses: alike(0.7, 0.7, 0.7)}, {ID: "Ben", Decided: true, Exemplars: 9, Likenesses: alike(0.6, 0.6, 0.6)}}, "Anna"},
		"most of a group is like it": {
			[]candidate{{ID: "group", Exemplars: 6, Likenesses: alike(0.6, 0.6, 0.6, 0.42, 0.42)}}, "group"},
		"it is too different from two of six": {
			[]candidate{{ID: "group", Exemplars: 6, Likenesses: alike(0.9, 0.9, 0.9, 0.9)}}, ""},
		"it is at the edge of a group": {
			[]candidate{{ID: "group", Exemplars: 7, Likenesses: alike(0.9, 0.9, 0.9, 0.45, 0.45, 0.45)}}, ""},
		"two faces have to be more alike": {
			[]candidate{{ID: "group", Exemplars: 2, Likenesses: alike(0.7, 0.58)}}, ""},
		"both of two faces are like it": {
			[]candidate{{ID: "group", Exemplars: 2, Likenesses: alike(0.7, 0.61)}}, "group"},
	} {
		if got, clear := choose(limits, test.candidates); got.ID != test.want || clear != (test.want != "") {
			t.Errorf("%s: %q, want %q", name, got.ID, test.want)
		}
	}
}

func TestWhoBecomesPartOfWhom(t *testing.T) {
	limits := ofModel[media.SFace]
	groups := likely{One: "one", Other: "other", Likeness: 0.55, OneMoves: true, OtherMoves: true, OneExemplars: 9, OtherExemplars: 5}
	with := func(change func(*likely)) likely {
		pair := groups
		change(&pair)
		return pair
	}
	for name, test := range map[string]struct {
		pairs       []likely
		goes, stays string
	}{
		"nobody is there":      {nil, "", ""},
		"the smaller one goes": {[]likely{groups}, "other", "one"},
		"they are not alike enough": {
			[]likely{with(func(pair *likely) { pair.Likeness = 0.49 })}, "", ""},
		"one of them has two clear faces": {
			[]likely{with(func(pair *likely) { pair.OtherExemplars = 2 })}, "", ""},
		"somebody has decided about the smaller one": {
			[]likely{with(func(pair *likely) { pair.OtherMoves = false })}, "one", "other"},
		"somebody has decided about both": {
			[]likely{with(func(pair *likely) { pair.OneMoves, pair.OtherMoves = false, false })}, "", ""},
		"it is nearly as much like somebody else with a name": {
			[]likely{
				with(func(pair *likely) { pair.OneMoves, pair.OneNamed = false, true }),
				{One: "Ben", Other: "other", Likeness: 0.48, OneNamed: true, OtherMoves: true, OneExemplars: 9, OtherExemplars: 5},
			}, "", ""},
		"somebody else with a name is further away": {
			[]likely{
				with(func(pair *likely) { pair.OneMoves, pair.OneNamed = false, true }),
				{One: "Ben", Other: "other", Likeness: 0.46, OneNamed: true, OtherMoves: true, OneExemplars: 9, OtherExemplars: 5},
			}, "other", "one"},
		"the closest ones may not, but others may": {
			[]likely{
				with(func(pair *likely) { pair.OneMoves, pair.OtherMoves = false, false }),
				{One: "other", Other: "third", Likeness: 0.52, OtherMoves: true, OneExemplars: 5, OtherExemplars: 5},
			}, "third", "other"},
	} {
		if clear, found := moves(limits, test.pairs); clear.Goes != test.goes || clear.Stays != test.stays || found != (test.goes != "") {
			t.Errorf("%s: %q becomes part of %q, want %q of %q", name, clear.Goes, clear.Stays, test.goes, test.stays)
		}
	}
}
