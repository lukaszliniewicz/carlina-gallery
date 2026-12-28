package media

import (
	"cmp"
	"image"
	"math"
	"slices"
)

// candidate is what the detector says about one place in a picture, in pixels:
// x, y, width and height of a box, x and y of five points, and a score.
type candidate [15]float64

func (found candidate) score() float64 { return found[14] }

func (found candidate) longerSide() float64 { return max(found[2], found[3]) }

// scaled is the same face in a picture of another size.
func (found candidate) scaled(factor float64) candidate {
	for index := range len(found) - 1 {
		found[index] *= factor
	}
	return found
}

// moved is a face from a part of a photo at its place in the photo.
func (found candidate) moved(by image.Point) candidate {
	found[0], found[1] = found[0]+float64(by.X), found[1]+float64(by.Y)
	for index := 4; index < len(found)-1; index += 2 {
		found[index], found[index+1] = found[index]+float64(by.X), found[index+1]+float64(by.Y)
	}
	return found
}

// mergeCandidates keeps the best candidate for every face. The detector has many
// for each. In a close-up, the larger picture also gives boxes around a part of the
// face, which lie in the box of the whole one.
func mergeCandidates(candidates []candidate) []candidate {
	slices.SortStableFunc(candidates, func(left, right candidate) int { return cmp.Compare(right.score(), left.score()) })
	var faces []candidate
	for _, found := range candidates {
		if !slices.ContainsFunc(faces, func(better candidate) bool { return sameFace(better, found) }) {
			faces = append(faces, found)
		}
	}
	return faces
}

func sameFace(left, right candidate) bool {
	width := min(left[0]+left[2], right[0]+right[2]) - max(left[0], right[0])
	height := min(left[1]+left[3], right[1]+right[3]) - max(left[1], right[1])
	if width <= 0 || height <= 0 {
		return false
	}
	shared, first, second := width*height, left[2]*left[3], right[2]*right[3]
	return shared > 0.3*(first+second-shared) || shared > 0.6*min(first, second)
}

// valid leaves out what no picture can have, so that nothing odd reaches the
// database.
func (found candidate) valid() bool {
	for _, value := range found {
		if math.IsNaN(value) || math.Abs(value) > 1e6 {
			return false
		}
	}
	return found[2] > 0 && found[3] > 0 && found.score() > 0 && found.score() <= 1
}
