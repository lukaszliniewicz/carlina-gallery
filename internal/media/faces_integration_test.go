//go:build integration

package media

import (
	"bytes"
	"embed"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"os"
	"slices"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

// testdata/faces/SOURCES.md says where the pictures come from.
//
//go:embed testdata/faces/*.jpg
var facePictures embed.FS

func facePicture(t *testing.T, name string) (contents []byte, picture image.Image) {
	t.Helper()
	contents, err := facePictures.ReadFile("testdata/faces/" + name)
	if err != nil {
		t.Fatal(err)
	}
	picture, err = jpeg.Decode(bytes.NewReader(contents))
	if err != nil {
		t.Fatal(err)
	}
	return contents, picture
}

// TestFindFacesInPictures runs inside the image; see the test of the previews.
func TestFindFacesInPictures(t *testing.T) {
	if os.Getenv("CARLINA_PREVIEW_TEST_ENABLED") != "1" {
		t.Skip("CARLINA_PREVIEW_TEST_ENABLED is not set")
	}
	root := t.TempDir()
	renderer, err := NewRenderer(RendererOptions{
		VIPSCommand: "vips", TemporaryRoot: root,
		PicturesCommand: "carlina-pictures", FacesCommand: "carlina-faces", FaceModel: "/usr/local/share/carlina-gallery/yunet.onnx",
		SFaceModel: "/usr/local/share/carlina-gallery/sface.onnx",
	})
	if err != nil {
		t.Fatal(err)
	}
	find := func(t *testing.T, contents []byte, size image.Point) (faces []Face, cutOuts [][]byte) {
		t.Helper()
		err := renderer.FindFaces(t.Context(), previewSource(contents, size.X, size.Y, imageformat.FormatJPEG), func(found []Face) error {
			faces = found
			for _, face := range faces {
				cutOut, err := os.ReadFile(face.Path)
				if err != nil {
					return err
				}
				cutOuts = append(cutOuts, cutOut)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return faces, cutOuts
	}
	// The points of a face in pixels of the photo.
	points := func(face Face, size image.Point) (points [5][2]float64) {
		for index := range points {
			points[index] = [2]float64{face.Landmarks[2*index] * float64(size.X), face.Landmarks[2*index+1] * float64(size.Y)}
		}
		return points
	}
	// The points of the model move by some hundredths of the face from one version of
	// a picture to the next.
	near := func(got, want [5][2]float64, pixels int) bool {
		for index := range got {
			if math.Hypot(got[index][0]-want[index][0], got[index][1]-want[index][1]) > float64(pixels)/10 {
				return false
			}
		}
		return true
	}

	alike := func(t *testing.T, one, other []float32) (product float64) {
		t.Helper()
		if len(one) != 128 || len(other) != 128 {
			t.Fatalf("vectors of %d and %d numbers", len(one), len(other))
		}
		for index := range one {
			product += float64(one[index]) * float64(other[index])
		}
		return product
	}

	colour, picture := facePicture(t, "colour.jpg")
	size := picture.Bounds().Size()
	upright, _ := find(t, colour, size)
	if len(upright) != 1 {
		t.Fatalf("%d faces in the portrait", len(upright))
	}

	t.Run("the points are where they belong", func(t *testing.T) {
		// Read from the picture by eye.
		want := [5][2]float64{{280, 160}, {322, 160}, {312, 205}, {278, 235}, {325, 232}}
		if got := points(upright[0], size); !near(got, want, upright[0].Pixels) {
			t.Errorf("points = %v, want about %v", got, want)
		}
	})

	t.Run("a cut-out that was lost", func(t *testing.T) {
		faces, cutOuts := find(t, colour, size)
		if err := renderer.CutOutAgain(t.Context(), previewSource(colour, size.X, size.Y, imageformat.FormatJPEG), faces, func(again []Face) error {
			contents, err := os.ReadFile(again[0].Path)
			if err != nil {
				return err
			}
			before, err := jpeg.Decode(bytes.NewReader(cutOuts[0]))
			if err != nil {
				return err
			}
			after, err := jpeg.Decode(bytes.NewReader(contents))
			if err != nil {
				return err
			}
			if after.Bounds() != before.Bounds() {
				t.Errorf("the cut-out has %v, want %v", after.Bounds(), before.Bounds())
			}
			vectors, err := renderer.DescribeFaces(t.Context(), SFace, []CutOut{
				{JPEG: cutOuts[0], Area: faces[0].CutOut, Landmarks: faces[0].Landmarks}, {JPEG: contents, Area: again[0].CutOut, Landmarks: again[0].Landmarks},
			})
			if err != nil {
				return err
			}
			if likeness := alike(t, vectors[0], vectors[1]); likeness < 0.98 {
				t.Errorf("the likeness of the two is %.3f", likeness)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a photo that lies on its side", func(t *testing.T) {
		lying := image.NewNRGBA(image.Rect(0, 0, size.Y, size.X))
		for y := range size.Y {
			for x := range size.X {
				lying.Set(y, size.X-1-x, picture.At(x, y))
			}
		}
		contents, err := injectEXIFOrientation(previewJPEG(t, lying), 6)
		if err != nil {
			t.Fatal(err)
		}
		faces, cutOuts := find(t, contents, size)
		if len(faces) != 1 || !near(points(faces[0], size), points(upright[0], size), upright[0].Pixels) {
			t.Fatalf("faces = %+v, want %+v", faces, upright)
		}
		cutOut, err := jpeg.Decode(bytes.NewReader(cutOuts[0]))
		if err != nil {
			t.Fatal(err)
		}
		// The cut-out shows the same part of the photo the right way up.
		area := faces[0].CutOut
		left, top := area.X*float64(size.X), area.Y*float64(size.Y)
		scale := area.Width * float64(size.X) / float64(cutOut.Bounds().Dx())
		for _, at := range []image.Point{{X: 40, Y: 40}, {X: 200, Y: 60}, {X: 60, Y: 300}} {
			got := color.NRGBAModel.Convert(cutOut.At(at.X, at.Y)).(color.NRGBA)
			want := color.NRGBAModel.Convert(picture.At(int(left+float64(at.X)*scale), int(top+float64(at.Y)*scale))).(color.NRGBA)
			if !colorNear(got, want, 60) {
				t.Errorf("colour at %v = %v, want about %v", at, got, want)
			}
		}
	})

	t.Run("a group", func(t *testing.T) {
		contents, picture := facePicture(t, "group.jpg")
		faces, cutOuts := find(t, contents, picture.Bounds().Size())
		if len(faces) != 11 { // Half the size shows only nine of them.
			t.Errorf("found %d faces, want 11", len(faces))
		}
		for index, face := range faces {
			if face.Pixels < 35 || face.Pixels > 90 {
				t.Errorf("a face of %d pixels at %v", face.Pixels, face.Box)
			}
			cutOut, err := jpeg.DecodeConfig(bytes.NewReader(cutOuts[index]))
			if err != nil {
				t.Fatal(err)
			}
			want := face.CutOut.Width * float64(picture.Bounds().Dx())
			if math.Abs(float64(cutOut.Width)-want) > 0.5 {
				t.Errorf("a cut-out of %.0f pixels has become %d wide", want, cutOut.Width)
			}
		}
	})

	t.Run("a face that fills the photo", func(t *testing.T) {
		// The model does not see it in the larger one of the two pictures.
		contents, picture := facePicture(t, "close-up.jpg")
		faces, cutOuts := find(t, contents, picture.Bounds().Size())
		if len(faces) != 1 || faces[0].Pixels < 750 || faces[0].Pixels > 900 {
			t.Fatalf("faces = %+v", faces)
		}
		cutOut, err := jpeg.DecodeConfig(bytes.NewReader(cutOuts[0]))
		if err != nil {
			t.Fatal(err)
		}
		if pixels := float64(cutOut.Height) * faces[0].Box.Height / faces[0].CutOut.Height; math.Abs(pixels-cutOutFace) > 10 {
			t.Errorf("the face has %.0f pixels in its cut-out", pixels)
		}
	})

	t.Run("a face at the edge", func(t *testing.T) {
		_, picture := facePicture(t, "close-up.jpg")
		part := image.NewGray(image.Rect(0, 0, 480, 1000))
		draw.Draw(part, part.Bounds(), picture, image.Pt(258, 0), draw.Src)
		faces, _ := find(t, previewJPEG(t, part), part.Bounds().Size())
		if len(faces) != 1 || faces[0].Box.X != 0 || faces[0].CutOut.X != 0 || faces[0].CutOut.Width != 1 {
			t.Errorf("faces = %+v", faces)
		}
	})

	t.Run("no face", func(t *testing.T) {
		contents, picture := facePicture(t, "no-face.jpg")
		if faces, _ := find(t, contents, picture.Bounds().Size()); len(faces) != 0 {
			t.Errorf("faces = %+v", faces)
		}
	})

	t.Run("the same person", func(t *testing.T) {
		describe := func(contents []byte, size image.Point) [][]float32 {
			t.Helper()
			faces, pictures := find(t, contents, size)
			cutOuts := make([]CutOut, len(faces))
			for index, face := range faces {
				cutOuts[index] = CutOut{JPEG: pictures[index], Area: face.CutOut, Landmarks: face.Landmarks}
			}
			vectors, err := renderer.DescribeFaces(t.Context(), SFace, cutOuts)
			if err != nil {
				t.Fatal(err)
			}
			return vectors
		}
		contents, picture := facePicture(t, "group.jpg")
		group := describe(contents, picture.Bounds().Size())
		contents, picture = facePicture(t, "profile.jpg")
		roosevelt := describe(contents, picture.Bounds().Size())
		if len(roosevelt) != 1 {
			t.Fatalf("%d faces in the profile", len(roosevelt))
		}
		// He is one of the eleven, seen from another side and much smaller. The code of
		// OpenCV comes to 0.45 for him and 0.29 for the next one.
		var likeness []float64
		for _, face := range group {
			likeness = append(likeness, alike(t, roosevelt[0], face))
		}
		slices.Sort(likeness)
		if last := len(likeness) - 1; likeness[last] < 0.42 || likeness[last-1] > 0.35 {
			t.Errorf("likeness to the faces in the group = %.2f, want one far above the others", likeness)
		}

		// A tilted head is turned upright for the model.
		contents, picture = facePicture(t, "close-up.jpg")
		size := picture.Bounds().Size()
		upright := describe(contents, size)
		tilted := image.NewGray(picture.Bounds())
		sine, cosine := math.Sincos(math.Pi / 9)
		for y := range size.Y {
			for x := range size.X {
				right, down := float64(x-size.X/2), float64(y-size.Y/2)
				tilted.Set(x, y, picture.At(size.X/2+int(right*cosine-down*sine), size.Y/2+int(right*sine+down*cosine)))
			}
		}
		if again := describe(previewJPEG(t, tilted), size); len(upright) != 1 || len(again) != 1 || alike(t, upright[0], again[0]) < 0.8 {
			t.Errorf("%d and %d faces, or not the same one", len(upright), len(again))
		}
	})

	t.Run("a face that somebody has marked", func(t *testing.T) {
		mark := func(t *testing.T, contents []byte, size image.Point, area Box, lookForPoints bool) (marked MarkedFace, cutOut image.Config) {
			t.Helper()
			err := renderer.RefineMarked(t.Context(), previewSource(contents, size.X, size.Y, imageformat.FormatJPEG), area, lookForPoints,
				func(made MarkedFace) error {
					marked = made
					file, err := os.Open(made.Face.Path)
					if err != nil {
						return err
					}
					defer file.Close()
					cutOut, err = jpeg.DecodeConfig(file)
					return err
				})
			if err != nil {
				t.Fatal(err)
			}
			return marked, cutOut
		}
		for name, room := range map[string]float64{"colour.jpg": 0.5, "close-up.jpg": 0} {
			contents, picture := facePicture(t, name)
			size := picture.Bounds().Size()
			faces, _ := find(t, contents, size)
			box := faces[0].Box
			left, top := max(0, box.X-room*box.Width), max(0, box.Y-room*box.Height)
			frame := Box{X: left, Y: top, Width: min(1, box.X+(1+room)*box.Width) - left, Height: min(1, box.Y+(1+room)*box.Height) - top}

			marked, cutOut := mark(t, contents, size, frame, true)
			if !marked.Found || !near(points(marked.Face, size), points(faces[0], size), faces[0].Pixels) {
				t.Errorf("%s: %+v, want the face %+v", name, marked, faces[0])
			}
			if shared := Overlap(marked.Face.CutOut, faces[0].CutOut); shared < 0.8 || cutOut.Width < 100 {
				t.Errorf("%s: the cut-out is %d wide and shares %.2f with that of the find", name, cutOut.Width, shared)
			}
			if plain, cutOut := mark(t, contents, size, frame, false); plain.Found || plain.Face.Landmarks != [10]float64{} || cutOut.Width < 100 {
				t.Errorf("%s: without a search = %+v and a cut-out %d wide", name, plain, cutOut.Width)
			}
		}
		contents, picture := facePicture(t, "no-face.jpg")
		if marked, _ := mark(t, contents, picture.Bounds().Size(), Box{X: 0.4, Y: 0.4, Width: 0.2, Height: 0.2}, true); marked.Found {
			t.Errorf("found points where there is no face: %+v", marked)
		}
	})

	// A cut-out has to be enough for whatever compares faces later.
	t.Run("the points fit the cut-out", func(t *testing.T) {
		for _, name := range []string{"colour.jpg", "close-up.jpg"} {
			contents, picture := facePicture(t, name)
			faces, cutOuts := find(t, contents, picture.Bounds().Size())
			face := faces[0]
			cutOut, err := jpeg.DecodeConfig(bytes.NewReader(cutOuts[0]))
			if err != nil {
				t.Fatal(err)
			}
			size := image.Pt(cutOut.Width, cutOut.Height)
			again, _ := find(t, cutOuts[0], size)
			if len(again) != 1 {
				t.Fatalf("%s: %d faces in the cut-out", name, len(again))
			}
			want := points(face, picture.Bounds().Size())
			for index := range want {
				want[index][0] = (want[index][0]/float64(picture.Bounds().Dx()) - face.CutOut.X) / face.CutOut.Width * float64(size.X)
				want[index][1] = (want[index][1]/float64(picture.Bounds().Dy()) - face.CutOut.Y) / face.CutOut.Height * float64(size.Y)
			}
			if got := points(again[0], size); !near(got, want, again[0].Pixels) {
				t.Errorf("%s: points in the cut-out = %v, want %v", name, got, want)
			}
		}
	})
	assertEmptyDirectory(t, root)
}
