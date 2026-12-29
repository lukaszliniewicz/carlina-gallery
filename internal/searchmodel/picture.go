package searchmodel

import (
	"bytes"
	"errors"
	"image"
	"image/draw"
	_ "image/jpeg" // Previews are JPEG, and the pictures of the check are PNG.
	_ "image/png"
	"math"
)

const (
	// pictureSide is the size of the pictures that the model knows.
	pictureSide = 224
	// largestPreview is above the longer side of every medium preview.
	largestPreview = 4096
	// shareBits is the precision of the shares in share.
	shareBits = 22
)

// ErrPicture means that something is no picture that the model can get.
var ErrPicture = errors.New("the picture for the search model is damaged or too large")

// shrink returns red, green and blue of every pixel of a picture that was squeezed into
// a square. The model learned with such pictures.
//
// It is the bicubic filter of Pillow 12, with the same whole numbers, so that every
// computer comes to the same result.
//
// It reads only previews, which the gallery has made itself from the photos, in a process
// with limits. That is why it does without another one.
func shrink(contents []byte) ([]byte, error) {
	config, _, err := image.DecodeConfig(bytes.NewReader(contents))
	if err != nil || max(config.Width, config.Height) > largestPreview {
		return nil, ErrPicture
	}
	picture, _, err := image.Decode(bytes.NewReader(contents))
	if err != nil {
		return nil, ErrPicture
	}
	size := picture.Bounds().Size()
	source := image.NewRGBA(image.Rectangle{Max: size})
	draw.Draw(source, source.Bounds(), picture, picture.Bounds().Min, draw.Src)

	narrow := make([]byte, 3*pictureSide*size.Y)
	for x, share := range sharesOf(size.X) {
		for y := range size.Y {
			for colour := range 3 {
				narrow[3*(y*pictureSide+x)+colour] = share.of(source.Pix[y*source.Stride+colour:], 4)
			}
		}
	}
	small := make([]byte, 3*pictureSide*pictureSide)
	for y, share := range sharesOf(size.Y) {
		for value := range 3 * pictureSide {
			small[3*pictureSide*y+value] = share.of(narrow[value:], 3*pictureSide)
		}
	}
	return small, nil
}

// share says how much of each pixel of a line goes into one new pixel.
type share struct {
	first int
	parts []int
}

func (share share) of(line []byte, step int) byte {
	sum := 1 << (shareBits - 1)
	for index, part := range share.parts {
		sum += part * int(line[(share.first+index)*step])
	}
	return byte(min(max(sum>>shareBits, 0), 255))
}

func sharesOf(length int) (shares [pictureSide]share) {
	scale := float64(length) / pictureSide
	wide := max(scale, 1)
	perPixel := 1 / wide
	for index := range shares {
		middle := float64((float64(index) + 0.5) * scale)
		first, last := max(int(middle-float64(2*wide)+0.5), 0), min(int(middle+float64(2*wide)+0.5), length)
		weights, sum := make([]float64, last-first), 0.0
		for at := range weights {
			weights[at] = bicubic((float64(first+at) - middle + 0.5) * perPixel)
			sum += weights[at]
		}
		shares[index] = share{first: first, parts: make([]int, len(weights))}
		for at, weight := range weights {
			shares[index].parts[at] = int(math.Round(weight / sum * (1 << shareBits)))
		}
	}
	return shares
}

// bicubic has the steps of Pillow in the same order. The conversions keep a compiler from
// joining two of them, which some processors round in another way.
func bicubic(distance float64) float64 {
	switch distance = math.Abs(distance); {
	case distance < 1:
		return float64(float64(float64(1.5*distance)-2.5)*distance*distance) + 1
	case distance < 2:
		return (float64((float64((distance-5)*distance)+8)*distance) - 4) * -0.5
	}
	return 0
}
