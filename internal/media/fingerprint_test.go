package media

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"math/bits"
	"math/rand"
	"testing"
)

// scenery paints soft hills of light that depend on the number only, at any size.
func scenery(number int64, width, height int) image.Image {
	random := rand.New(rand.NewSource(number))
	type hill struct{ x, y, size, light float64 }
	hills := make([]hill, 12)
	for index := range hills {
		hills[index] = hill{random.Float64(), random.Float64(), 0.05 + random.Float64()/4, random.Float64()*2 - 1}
	}
	picture := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			light := 0.5
			for _, hill := range hills {
				dx, dy := float64(x)/float64(width)-hill.x, float64(y)/float64(height)-hill.y
				light += hill.light * math.Exp(-(dx*dx+dy*dy)/(hill.size*hill.size)) / 2
			}
			level := uint8(255 * min(max(light, 0), 1))
			picture.SetNRGBA(x, y, color.NRGBA{R: level, G: level / 2, B: 255 - level, A: 255})
		}
	}
	return picture
}

func savedAgain(t *testing.T, picture image.Image, quality int) image.Image {
	t.Helper()
	var file bytes.Buffer
	if err := jpeg.Encode(&file, picture, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatal(err)
	}
	decoded, err := jpeg.Decode(&file)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestFingerprintsOfCopiesAreNearAndOfOtherPhotosAreNot(t *testing.T) {
	t.Parallel()
	const photos, near, far = 12, 6, 14
	originals := make([]uint64, photos)
	for number := range originals {
		originals[number] = Fingerprint(scenery(int64(number), 540, 360))
	}
	for number, original := range originals {
		for name, copied := range map[string]image.Image{
			"smaller":            scenery(int64(number), 270, 180),
			"slightly stretched": scenery(int64(number), 531, 360),
			"saved badly":        savedAgain(t, scenery(int64(number), 540, 360), 30),
			"small and bad":      savedAgain(t, scenery(int64(number), 150, 100), 50),
			"fewer than 32 rows": scenery(int64(number), 45, 30),
		} {
			if distance := bits.OnesCount64(original ^ Fingerprint(copied)); distance > near {
				t.Errorf("photo %d, %s: %d bits differ", number, name, distance)
			}
		}
		for other := range number {
			if distance := bits.OnesCount64(original ^ originals[other]); distance < far {
				t.Errorf("photos %d and %d: only %d bits differ", number, other, distance)
			}
		}
	}
	for _, size := range []image.Point{{X: 3, Y: 2}, {X: 30, Y: 20}, {X: 1, Y: 400}, {X: 48, Y: 32}} {
		white := image.NewGray(image.Rectangle{Max: size})
		for index := range white.Pix {
			white.Pix[index] = 255
		}
		if got := Fingerprint(white); got != 0 {
			t.Errorf("fingerprint of a white picture of %v = %x", size, got)
		}
	}
}
