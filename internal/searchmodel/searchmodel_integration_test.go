//go:build integration

package searchmodel

import (
	"embed"
	"image/color"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

//go:embed testdata/*.onnx
var smallModels embed.FS

// These run in the image of the gallery, see scripts/test-image.sh.
func program(t *testing.T) string {
	t.Helper()
	command, err := exec.LookPath(Program)
	if err != nil {
		t.Skip(Program + " is only in the image")
	}
	return command
}

func TestTheProgramWithSmallModels(t *testing.T) {
	command, folder := program(t), t.TempDir()
	file := func(name string) string {
		contents, err := smallModels.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(folder, name)
		if err := os.WriteFile(path, contents, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// Both models answer with what they were given. As a vector, it has the length 1.
	expect := func(got []float32, want func(index int) float64) {
		t.Helper()
		var length float64
		for index := range Dimension {
			length += want(index) * want(index)
		}
		if len(got) != Dimension {
			t.Fatalf("%d numbers", len(got))
		}
		for index, number := range got {
			if wanted := want(index) / math.Sqrt(length); math.Abs(float64(number)-wanted) > 1e-5 {
				t.Fatalf("number %d is %v, want %v", index, number, wanted)
			}
		}
	}

	pictures := NewPictures(command, file("pictures.onnx"), 2)
	defer pictures.Close()
	for _, blue := range []uint8{0, 255} {
		numbers, err := pictures.Embed(t.Context(), pngOf(t, pictureSide, pictureSide, func(_, y int) color.RGBA {
			return color.RGBA{R: 255, G: uint8(y / 14), B: blue, A: 255}
		}))
		if err != nil {
			t.Fatal(err)
		}
		expect(numbers, func(index int) float64 {
			colours := [3]float64{255, float64(index % 256 / 16), float64(blue)}
			return colours[index/256]/127.5 - 1
		})
	}

	texts := NewTexts(command, file("texts.onnx"), 1)
	defer texts.Close()
	numbers, err := texts.Embed(t.Context(), "mountain hut in snow")
	if err != nil {
		t.Fatal(err)
	}
	want := [textPieces]float64{53074, 43309, 575, 8529, endOfText}
	expect(numbers, func(index int) float64 { return want[index%textPieces] })

	wrong := NewTexts(command, file("pictures.onnx"), 1)
	if _, err := wrong.Embed(t.Context(), "snow"); err == nil {
		t.Error("the model for pictures reads texts")
	} else if code, _, _ := media.ClassifyRenderError(err); code != "media.search_failed" {
		t.Errorf("a wrong model is reported as %q: %v", code, err)
	}
}

// CARLINA_SEARCH_MODEL is the folder with the two files that
// scripts/make_search_model.py makes.
func TestTheModelFindsWhatATextSays(t *testing.T) {
	folder := os.Getenv("CARLINA_SEARCH_MODEL")
	if folder == "" {
		t.Skip("CARLINA_SEARCH_MODEL is not set")
	}
	pictures := NewPictures(program(t), filepath.Join(folder, "siglip2-pictures.onnx"), 2)
	defer pictures.Close()
	texts := NewTexts(program(t), filepath.Join(folder, "siglip2-texts.onnx"), 2)
	defer texts.Close()

	white, black := color.RGBA{255, 255, 255, 255}, color.RGBA{0, 0, 0, 255}
	drawn := map[string]func(x, y int) color.RGBA{
		"circle": func(x, y int) color.RGBA {
			if (x-300)*(x-300)+(y-200)*(y-200) < 150*150 {
				return color.RGBA{220, 20, 30, 255}
			}
			return white
		},
		"chessboard": func(x, y int) color.RGBA {
			if (x/75+y/50)%2 == 0 {
				return black
			}
			return white
		},
		"flag": func(_, y int) color.RGBA {
			if y < 200 {
				return color.RGBA{0, 87, 183, 255}
			}
			return color.RGBA{255, 215, 0, 255}
		},
	}
	vectors := map[string][]float32{}
	for name, draw := range drawn {
		vector, err := pictures.Embed(t.Context(), pngOf(t, 600, 400, draw))
		if err != nil {
			t.Fatal(err)
		}
		vectors[name] = vector
	}
	for text, want := range map[string]string{
		"a red circle": "circle", "czerwone koło": "circle", "a chessboard": "chessboard", "szachownica": "chessboard",
		"the flag of Ukraine": "flag", "flaga Ukrainy": "flag",
	} {
		vector, err := texts.Embed(t.Context(), text)
		if err != nil {
			t.Fatal(err)
		}
		best, name := -1.0, ""
		for candidate, picture := range vectors {
			var likeness float64
			for index := range vector {
				likeness += float64(vector[index]) * float64(picture[index])
			}
			t.Logf("%s, %s: %.3f", text, candidate, likeness)
			if likeness > best {
				best, name = likeness, candidate
			}
		}
		if name != want {
			t.Errorf("%q finds the %s", text, name)
		}
	}
}
