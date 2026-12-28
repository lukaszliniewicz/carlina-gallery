package media

import (
	"image"
	"image/color"
	"math"
	"slices"
)

// Fingerprint sums up what a picture shows in 64 bits. Two copies of a photo that
// were scaled or saved again differ in a few bits at most, two different photos
// in about half of them.
//
// It looks at the brightness only: the picture is shrunk to 32 by 32 fields, and
// each bit says whether one of the 64 coarsest patterns in it (a discrete cosine
// transform) is stronger than the middle one.
func Fingerprint(picture image.Image) uint64 {
	const fields, patterns = 32, 8
	bounds := picture.Bounds()
	// Every pixel belongs to one field. If there are fewer pixels than fields, a field
	// without any takes the one that lies there.
	pixels := func(field, start, length int) (from, to int) {
		from, to = (field*length+fields-1)/fields, ((field+1)*length+fields-1)/fields
		if from == to {
			from = field * length / fields
			to = from + 1
		}
		return start + from, start + to
	}
	var light [fields][fields]float64
	for row := range fields {
		top, bottom := pixels(row, bounds.Min.Y, bounds.Dy())
		for column := range fields {
			left, right := pixels(column, bounds.Min.X, bounds.Dx())
			for y := top; y < bottom; y++ {
				for x := left; x < right; x++ {
					light[row][column] += float64(color.GrayModel.Convert(picture.At(x, y)).(color.Gray).Y)
				}
			}
			light[row][column] /= float64((bottom - top) * (right - left))
		}
	}
	strengths := make([]float64, 0, patterns*patterns)
	for v := range patterns {
		for u := range patterns {
			strength := 0.0
			for row := range fields {
				for column := range fields {
					strength += light[row][column] *
						math.Cos(math.Pi*float64(v)*(float64(row)+0.5)/fields) * math.Cos(math.Pi*float64(u)*(float64(column)+0.5)/fields)
				}
			}
			// The first pattern is the brightness of the whole picture. Rounding
			// gives pictures of a single colour the same fingerprint.
			if u == 0 && v == 0 {
				strength = 0
			}
			strengths = append(strengths, math.Round(strength))
		}
	}
	middle := slices.Sorted(slices.Values(strengths))[len(strengths)/2]
	var fingerprint uint64
	for index, strength := range strengths {
		if strength > middle {
			fingerprint |= 1 << index
		}
	}
	return fingerprint
}
