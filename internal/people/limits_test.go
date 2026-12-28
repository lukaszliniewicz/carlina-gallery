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
			[]candidate{{ID: "Anna", Decided: true, Exemplars: 40, Likenesses: alike(0.7, 0.6, 0.56)}}, "Anna"},
		"only two confirmed faces are like it": {
			[]candidate{{ID: "Anna", Decided: true, Exemplars: 40, Likenesses: alike(0.9, 0.9, 0.5)}}, ""},
		"one confirmed face is nearly the same picture": {
			[]candidate{{ID: "Anna", Exemplars: 1, Likenesses: alike(0.95)}}, ""},
		"two people are nearly as close": {
			[]candidate{{ID: "Anna", Decided: true, Exemplars: 9, Likenesses: alike(0.7, 0.7, 0.7)}, {ID: "Ben", Decided: true, Exemplars: 9, Likenesses: alike(0.65, 0.65, 0.65)}}, ""},
		"a group is nearly as close as a person": {
			[]candidate{{ID: "Anna", Decided: true, Exemplars: 9, Likenesses: alike(0.7, 0.7, 0.7)}, {ID: "group", Exemplars: 9, Likenesses: alike(0.69)}}, ""},
		"the other one is further away": {
			[]candidate{{ID: "Anna", Decided: true, Exemplars: 9, Likenesses: alike(0.7, 0.7, 0.7)}, {ID: "Ben", Decided: true, Exemplars: 9, Likenesses: alike(0.6, 0.6, 0.6)}}, "Anna"},
		"most of a group is like it": {
			[]candidate{{ID: "group", Exemplars: 6, Likenesses: alike(0.6, 0.6, 0.6, 0.5, 0.5)}}, "group"},
		"it is too different from two of six": {
			[]candidate{{ID: "group", Exemplars: 6, Likenesses: alike(0.9, 0.9, 0.9, 0.9)}}, ""},
		"it is at the edge of a group": {
			[]candidate{{ID: "group", Exemplars: 7, Likenesses: alike(0.9, 0.9, 0.9, 0.5)}}, ""},
		"two faces have to be more alike": {
			[]candidate{{ID: "group", Exemplars: 2, Likenesses: alike(0.7, 0.6)}}, ""},
		"both of two faces are like it": {
			[]candidate{{ID: "group", Exemplars: 2, Likenesses: alike(0.7, 0.66)}}, "group"},
	} {
		if got, clear := choose(limits, test.candidates); got.ID != test.want || clear != (test.want != "") {
			t.Errorf("%s: %q, want %q", name, got.ID, test.want)
		}
	}
}
