package media

import (
	"bytes"
	"context"
	"image"
	"image/draw"
	"image/jpeg"
	"math"
	"math/cmplx"
)

// SFace names a model that tells faces apart, together with the way in which this
// file prepares a cut-out for it. Whoever changes that gives it a new name. All
// faces are then described again.
const SFace = "sface-2021dec-1"

// BuffaloL is the same for the ArcFace model of the package buffalo_l from InsightFace. It is
// not in the image, because not everybody may use it.
const BuffaloL = "buffalo-l-w600k-r50-1"

const (
	// facePictureEdge is the size of the pictures that models for faces know.
	facePictureEdge = 112
	// maximumCutOutEdge is above every cut-out of FindFaces.
	maximumCutOutEdge = 1024
)

// facePoints is where these models expect the points of Face.Landmarks, with x as
// the real part. The numbers are those of alignCrop in OpenCV.
var facePoints = [5]complex128{38.2946 + 51.6963i, 73.5318 + 51.5014i, 56.0252 + 71.7366i, 41.5493 + 92.3655i, 70.7299 + 92.2041i}

// CutOut is the picture of a face that FindFaces has made.
type CutOut struct {
	JPEG []byte
	// Area is the part of the photo that it shows. Landmarks are those of Face.
	Area      Box
	Landmarks [10]float64
}

// DescribeFaces returns a vector of length 1 for each face. The nearer two of them
// are, the more likely it is the same person. Vectors of different models have
// nothing to do with each other.
func (renderer *Renderer) DescribeFaces(ctx context.Context, model string, cutOuts []CutOut) ([][]float32, error) {
	describer, exists := renderer.describers[model]
	if !exists {
		return nil, renderFailure("media.tool_unavailable", "the model that tells faces apart is not on this machine", true)
	}
	pictures := make([]rgb, len(cutOuts))
	for index, cutOut := range cutOuts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		config, err := jpeg.DecodeConfig(bytes.NewReader(cutOut.JPEG))
		if err != nil || max(config.Width, config.Height) > maximumCutOutEdge {
			return nil, renderFailure("media.face_picture", "the cut-out of a face is damaged", false)
		}
		picture, err := jpeg.Decode(bytes.NewReader(cutOut.JPEG))
		if err != nil {
			return nil, renderFailure("media.face_picture", "the cut-out of a face is damaged", false)
		}
		pictures[index] = uprightFace(picture, cutOut)
	}
	vectors, err := describer.describe(ctx, pictures)
	if err != nil {
		return nil, err
	}
	for _, vector := range vectors {
		var length float64
		for _, number := range vector {
			length += float64(number) * float64(number)
		}
		if length = math.Sqrt(length); !(length > 0) || math.IsInf(length, 0) {
			return nil, renderFailure("media.faces_failed", "the model has no answer for a face", true)
		}
		for index := range vector {
			vector[index] = float32(float64(vector[index]) / length)
		}
	}
	return vectors, nil
}

// uprightFace turns, moves and scales a cut-out until the points of the face are as
// near as possible to facePoints. What the cut-out does not show is black.
func uprightFace(cutOut image.Image, face CutOut) rgb {
	size := cutOut.Bounds().Size()
	source := image.NewRGBA(image.Rectangle{Max: size})
	draw.Draw(source, source.Bounds(), cutOut, cutOut.Bounds().Min, draw.Src)

	// A product with a complex number turns and scales. This is the one with the
	// smallest squares of what is left between the points.
	var from [5]complex128
	var fromMiddle, toMiddle complex128
	for index := range from {
		from[index] = complex((face.Landmarks[2*index]-face.Area.X)/face.Area.Width*float64(size.X),
			(face.Landmarks[2*index+1]-face.Area.Y)/face.Area.Height*float64(size.Y))
		fromMiddle += from[index] / 5
		toMiddle += facePoints[index] / 5
	}
	var product complex128
	var spread float64
	for index := range from {
		product += cmplx.Conj(from[index]-fromMiddle) * (facePoints[index] - toMiddle)
		spread += real((from[index] - fromMiddle) * cmplx.Conj(from[index]-fromMiddle))
	}
	upright := rgb{width: facePictureEdge, height: facePictureEdge, pixels: make([]byte, 3*facePictureEdge*facePictureEdge)}
	if product == 0 {
		return upright // All points in one place are no face.
	}
	back := complex(spread, 0) / product

	// Where several pixels of the cut-out become one, it is their average.
	const maximumSteps = 8
	steps := int(min(maximumSteps, math.Ceil(cmplx.Abs(back))))
	for y := range facePictureEdge {
		for x := range facePictureEdge {
			var sum [3]float64
			for part := range steps * steps {
				at := complex(float64(x)+(float64(part%steps)+0.5)/float64(steps)-0.5, float64(y)+(float64(part/steps)+0.5)/float64(steps)-0.5)
				addPixel(&sum, source, (at-toMiddle)*back+fromMiddle)
			}
			for colour, value := range sum {
				upright.pixels[3*(y*facePictureEdge+x)+colour] = byte(math.Round(value / float64(steps*steps)))
			}
		}
	}
	return upright
}

// addPixel adds the colour between four pixels.
func addPixel(sum *[3]float64, source *image.RGBA, at complex128) {
	left, top := math.Floor(real(at)), math.Floor(imag(at))
	right, down := real(at)-left, imag(at)-top
	for corner, share := range [4]float64{(1 - right) * (1 - down), right * (1 - down), (1 - right) * down, right * down} {
		pixel := image.Pt(int(left)+corner%2, int(top)+corner/2)
		if share == 0 || !pixel.In(source.Rect) {
			continue
		}
		offset := source.PixOffset(pixel.X, pixel.Y)
		for colour := range sum {
			sum[colour] += share * float64(source.Pix[offset+colour])
		}
	}
}
