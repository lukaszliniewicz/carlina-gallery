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
	// ask is how alike two people are if it is worth a question.
	ask float64
}

// ofModel has the limits of the models. Faces of any other one all stay alone.
//
// Those of SFace are first guesses, on the careful side: two groups for one person
// are a question for somebody, while two people in one group are a lot of work.
//
//   - OpenCV gives 0.363 for a decision about one pair of faces. A library has
//     thousands of millions of pairs, so that is far too low here. In a few
//     photographs from public archives, two different people came to 0.36, and one
//     person to 0.45 to 0.52 within a year and to 0.27 to 0.34 after 21 years.
//   - PhotoPrism starts groups with SFace at 0.74 and takes faces in at 0.55 (it
//     has distances instead, 0.72 and 0.95).
//   - Other points for the eyes, nose and mouth move the likeness of the same two
//     pictures by up to 0.08.
//
// Before a release, a test with about 300 real photos has to replace the guesses. The
// photos are of one family over many years, and somebody has said whose each face is.
// It measures the likeness of all pairs of faces, apart for these:
//
//   - two pictures of one person, by the years between them (the same day, up to 1, 5,
//     10 and 20 years, and more), and by the age of a child in the younger picture. This
//     says how low near can be, and how many exemplars somebody needs to be found again
//     after years.
//   - two different people. start and twins have to be above all of these pairs, or above
//     all but one in a million, because a large library has so many of them.
//   - brothers and sisters, parents and children, and children of about the same age.
//     These are the pairs that are too much alike, and they say how large ahead has to be.
//   - both kinds by the size of the smaller face (50, 80, 112 and 200 pixels) and for
//     faces from the side, which says whether smallestFace and exemplarPixels are right.
//
// Then it sorts the photos in the order in which they were taken, and again in a random
// one, and counts: groups with two people in them, of which there should be none, groups
// for each person, faces that stay alone, and questions whose answer is no. ask is as low
// as it can be with about half of the answers yes.
var ofModel = map[string]limits{
	media.SFace: {near: 0.55, start: 0.65, twins: 0.75, ahead: 0.08, ask: 0.45},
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
	// maximumExemplars is for one person. They are spread over the years.
	maximumExemplars = 100
)
