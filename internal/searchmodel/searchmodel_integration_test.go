//go:build integration

package searchmodel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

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
		contents, err := tinyModels.ReadFile("tiny/" + name)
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
			likeness := alike(vector, picture)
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

func alike(one, other []float32) (likeness float64) {
	for index := range one {
		likeness += float64(one[index]) * float64(other[index])
	}
	return likeness
}

// A library can have previews in both formats, and one search goes through all of them.
// The model gets a JPEG XL by way of a JPEG. A PNG is no nearer and takes longer.
func TestTheFormatOfAPreviewMakesNoDifference(t *testing.T) {
	command := program(t)
	photos, err := filepath.Glob("../media/testdata/faces/*.jpg")
	if err != nil || len(photos) == 0 {
		t.Fatalf("no photos: %v", err)
	}
	renderer, err := media.NewRenderer(media.RendererOptions{VIPSCommand: "vips", PicturesCommand: media.PicturesProgram, TemporaryRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	converter := media.NewConverter(0)
	preview := func(photo []byte, format media.PreviewFormat, quality media.PreviewQuality) (contents []byte) {
		t.Helper()
		config, _, err := image.DecodeConfig(bytes.NewReader(photo))
		if err != nil {
			t.Fatal(err)
		}
		hash := sha256.Sum256(photo)
		err = renderer.RenderPreviews(t.Context(), media.Original{
			Reader: bytes.NewReader(photo), Bytes: int64(len(photo)), SHA256: hex.EncodeToString(hash[:]),
			Width: config.Width, Height: config.Height, Format: imageformat.FormatJPEG,
		}, []media.PreviewSize{media.PreviewMedium}, media.PreviewEncoding{Format: format, Quality: quality}, func(file media.PreviewFile) (err error) {
			contents, err = io.ReadAll(file.Reader)
			return err
		})
		if err == nil && format == media.PreviewJXL {
			contents, err = converter.JPEG(t.Context(), "preview", func(context.Context) ([]byte, error) { return contents, nil })
		}
		if err != nil {
			t.Fatal(err)
		}
		return contents
	}
	folder := os.Getenv("CARLINA_SEARCH_MODEL")
	pictures := NewPictures(command, filepath.Join(folder, picturesFile), 2)
	defer pictures.Close()
	for _, path := range photos {
		photo, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, quality := range []media.PreviewQuality{media.QualityBalanced, media.QualityFine} {
			var small [2][]byte
			var vectors [2][]float32
			for index, format := range []media.PreviewFormat{media.PreviewJPEG, media.PreviewJXL} {
				contents := preview(photo, format, quality)
				if small[index], err = shrink(contents); err != nil {
					t.Fatal(err)
				}
				if folder == "" {
					continue
				}
				if vectors[index], err = pictures.Embed(t.Context(), contents); err != nil {
					t.Fatal(err)
				}
			}
			var difference float64
			for index, value := range small[0] {
				difference += math.Abs(float64(value)-float64(small[1][index])) / float64(len(small[0]))
			}
			t.Logf("%s, %s: %.2f of 255, likeness %.4f", filepath.Base(path), quality, difference, alike(vectors[0], vectors[1]))
			// Two of these photos have a likeness between 0.53 and 0.77.
			if difference > 3 || folder != "" && alike(vectors[0], vectors[1]) < 0.98 {
				t.Errorf("%s is another picture as JPEG XL", filepath.Base(path))
			}
		}
	}
}
