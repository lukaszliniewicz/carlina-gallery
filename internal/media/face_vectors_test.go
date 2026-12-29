package media

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"slices"
	"testing"
)

// fixedDescriber has the same numbers for every face.
type fixedDescriber struct {
	pictures []rgb
	numbers  []float32
}

func (describer *fixedDescriber) describe(_ context.Context, pictures []rgb) ([][]float32, error) {
	describer.pictures = pictures
	return slices.Repeat([][]float32{slices.Clone(describer.numbers)}, len(pictures)), nil
}

func jpegBytes(t *testing.T, picture image.Image) []byte {
	t.Helper()
	var contents bytes.Buffer
	if err := jpeg.Encode(&contents, picture, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return contents.Bytes()
}

// The model knows faces of one size, the right way up, with the eyes and the mouth
// in one place. Wherever they are in a cut-out, they have to end up there.
func TestAFaceIsTurnedAndScaledForTheModel(t *testing.T) {
	t.Parallel()
	red := image.NewUniform(color.RGBA{R: 255, A: 255})
	for _, test := range []struct {
		name string
		// The first eye of the face is at start. turned is the direction to the right of
		// the face, whose length says how many pixels of the cut-out one of the model is.
		start, turned complex128
	}{
		{"as it is", 100 + 120i, 1},
		{"large and tilted", 150 + 110i, 2.5 + 1i},
		{"lying on its side", 280 + 130i, 2i},
		{"upside down", 280 + 280i, -1.5},
	} {
		// The part of the photo that the cut-out shows starts at a tenth of the photo and
		// is half as wide and a quarter as high as that.
		face := CutOut{Area: Box{X: 0.1, Y: 0.1, Width: 0.5, Height: 0.25}}
		picture := image.NewRGBA(image.Rect(0, 0, 400, 400))
		draw.Draw(picture, picture.Bounds(), image.White, image.Point{}, draw.Src)
		for index, point := range facePoints {
			at := test.start + (point-facePoints[0])*test.turned
			face.Landmarks[2*index] = 0.1 + real(at)/400*0.5
			face.Landmarks[2*index+1] = 0.1 + imag(at)/400*0.25
			centre := image.Pt(int(math.Round(real(at))), int(math.Round(imag(at))))
			draw.Draw(picture, image.Rectangle{Min: centre, Max: centre}.Inset(-6), red, image.Point{}, draw.Src)
		}
		upright := uprightFace(picture, face)
		if upright.width != 112 || upright.height != 112 || len(upright.pixels) != 3*112*112 {
			t.Fatalf("%s: a picture of %d by %d", test.name, upright.width, upright.height)
		}
		for index, point := range facePoints {
			offset := 3 * (int(math.Round(imag(point)))*112 + int(math.Round(real(point))))
			if got := upright.pixels[offset : offset+3]; !bytes.Equal(got, []byte{255, 0, 0}) {
				t.Errorf("%s: point %d has the colour %v", test.name, index, got)
			}
		}
	}

	white := image.NewGray(image.Rect(0, 0, 10, 10))
	draw.Draw(white, white.Bounds(), image.White, image.Point{}, draw.Src)
	if nowhere := uprightFace(white, CutOut{Area: Box{Width: 1, Height: 1}}); slices.Max(nowhere.pixels) != 0 {
		t.Error("a face whose points are all in one place has a picture")
	}
}

func TestDescribeFacesReturnsDirections(t *testing.T) {
	t.Parallel()
	face := CutOut{JPEG: jpegBytes(t, image.NewGray(image.Rect(0, 0, 60, 40))), Area: Box{Width: 1, Height: 1}, Landmarks: [10]float64{0.3, 0.3, 0.7, 0.3, 0.5, 0.5, 0.3, 0.7, 0.7, 0.7}}
	describer := &fixedDescriber{numbers: []float32{3, 0, -4}}
	renderer := &Renderer{describers: map[string]faceDescriber{"test": describer}}
	vectors, err := renderer.DescribeFaces(t.Context(), "test", []CutOut{face, face})
	if err != nil {
		t.Fatal(err)
	}
	if len(vectors) != 2 || !slices.Equal(vectors[1], []float32{0.6, 0, -0.8}) || len(describer.pictures) != 2 {
		t.Errorf("vectors = %v of %d pictures", vectors, len(describer.pictures))
	}

	given, stop := context.WithCancel(t.Context())
	stop()
	describer.pictures = nil
	if _, err := renderer.DescribeFaces(given, "test", []CutOut{face}); !errors.Is(err, context.Canceled) || describer.pictures != nil {
		t.Errorf("after the end of the job: %v, %d pictures", err, len(describer.pictures))
	}

	damaged, huge := face, face
	damaged.JPEG = face.JPEG[:100]
	huge.JPEG = jpegBytes(t, image.NewGray(image.Rect(0, 0, 1025, 4)))
	for _, test := range []struct {
		name, model string
		numbers     []float32
		face        CutOut
		code        string
		again       bool
	}{
		{"a model from elsewhere", "another", []float32{1}, face, "media.tool_unavailable", true},
		{"a damaged file", "test", []float32{1}, damaged, "media.face_picture", false},
		{"a file that is no cut-out", "test", []float32{1}, huge, "media.face_picture", false},
		{"no direction", "test", []float32{0, 0}, face, "media.faces_failed", true},
		{"no numbers", "test", []float32{float32(math.NaN())}, face, "media.faces_failed", true},
	} {
		describer.numbers = test.numbers
		_, err := renderer.DescribeFaces(t.Context(), test.model, []CutOut{test.face})
		if code, _, again := ClassifyRenderError(err); code != test.code || again != test.again {
			t.Errorf("%s: %q, again %t, want %q, %t", test.name, code, again, test.code, test.again)
		}
	}
}
