package people

import "github.com/lukaszliniewicz/carlina-gallery/internal/media"

// limits say how alike two faces have to be. The likeness of two faces is the cosine
// of the angle between their vectors: 1 for the same picture, and around 0 for
// strangers.
type limits struct {
	// near is how alike a face has to be to an exemplar for that one to count. It
	// takes several of them to give a face to somebody.
	near float64
	// start is how alike all faces of a new group are to each other.
	start float64
	// twins is how alike two faces are that are enough for a group.
	twins float64
	// ahead is by how much somebody with confirmed faces has to be closer than
	// everybody else.
	ahead float64
	// same is how alike two people are if they are one without a question.
	same float64
	// ask is how alike two people are if it is worth a question.
	ask float64
}

// ofModel has the limits of the models. Faces of any other one all stay alone.
//
// They are measured, with 1,645 photos of one family and its friends from more
// than 20 years. The names of 28 people were known for 817 of the faces, which makes
// 43,000 pairs of one person and 291,000 of two:
//
//   - One pair in 1,000 of two different people is at least 0.44 alike, one in 10,000
//     0.52, and the most alike are 0.59. start is above all of them.
//   - Half of the pairs of one person are more than 0.41 alike. At 0.44, it is 60 % of
//     those within a year, and 25 % of those with more than 15 years between them. A
//     single other face says little, therefore, and near is for several.
//   - With near at 0.48, a person with three such faces among up to 100 confirmed ones is
//     the wrong one in 4 of 10,215 cases, and at 0.44 in 39. Of the faces of somebody with
//     five confirmed ones, it finds 31 %, and 16 % at 0.55. With 20, it is 68 and 52 %.
//   - ahead has never made a difference. It is there for twins, who were not in the photos.
//   - Two groups that were at least 0.50 alike were always one person, and groups of two
//     different people at most 0.45. With the guesses from before and without same, 76
//     questions were open in the end, and somebody had 3.0 groups on average. Now it is 6
//     questions and 1.6 groups.
//   - Faces of 80 to 112 pixels are told apart as well as larger ones. In photos that lie
//     on their side, the detector finds faces, but not where the eyes are, and all of them
//     look alike to a model. It is less sure of these faces, see exemplarScore.
//
// The photos were sorted in the order in which they were taken and in two random ones. At
// most one face was with the wrong person.
//
// All of these numbers are for SFace. BuffaloL keeps strangers further apart, so its limits
// are lower. Of the faces of somebody with five confirmed ones, it finds 68 %, and 83 % with
// 20. If all five are ten years or more away, it is 54 % where SFace finds 13 %.
var ofModel = map[string]limits{
	media.SFace:    {near: 0.48, start: 0.60, twins: 0.70, ahead: 0.08, same: 0.50, ask: 0.40},
	media.BuffaloL: {near: 0.40, start: 0.50, twins: 0.60, ahead: 0.08, same: 0.45, ask: 0.30},
}

const (
	// several is how many faces it takes to be sure of something, and to be a group
	// that the page shows by itself.
	several = 3
	// smallestFace is the longer side of the smallest face that is sorted in, in
	// pixels of the original. Faces smaller than that are too much alike.
	smallestFace = 50
	// exemplarPixels is the same for a face that others are compared with. The model
	// gets faces of 112 pixels, so this one is made a little larger for it.
	exemplarPixels = 80
	// exemplarScore is how sure the detector has to be of such a face. It is less sure of
	// one that is turned away, looks down or lies on its side.
	exemplarScore = 0.85
	// maximumExemplars is for one person. They are spread over the years.
	maximumExemplars = 100
)
