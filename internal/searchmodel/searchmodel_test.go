package searchmodel

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/png"
	"slices"
	"strings"
	"testing"
)

func pngOf(t *testing.T, width, height int, colour func(x, y int) color.RGBA) []byte {
	t.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			picture.SetRGBA(x, y, colour(x, y))
		}
	}
	var contents bytes.Buffer
	if err := png.Encode(&contents, picture); err != nil {
		t.Fatal(err)
	}
	return contents.Bytes()
}

// The checksums are those of Image.resize((224, 224), Image.BICUBIC) in Pillow 12. Pillow
// 13 begins with the height of a tall picture, which gives other pixels. If this test
// fails after a change, the vectors that people have no longer fit.
func TestAPictureIsMadeSmallAsInPillow(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		width, height int
		want          string
	}{
		{301, 173, "37b1192d8023faedbcd152169d75b60fb8070709a52dd6aef428f0bac64056f5"},
		{100, 640, "e41989b13d77b411a218d2588fa40f607e9aeb0875b7b651361df628dd2a2425"},
		{768, 512, "513681331b88f299a9dd08df4348c397120b2be73412ef7ff9462ce234740639"},
	} {
		small, err := shrink(pngOf(t, test.width, test.height, func(x, y int) color.RGBA {
			return color.RGBA{R: uint8(x*x + 3*y), G: uint8(x * y), B: uint8((x/7 + y/5) % 2 * 255), A: 255}
		}))
		if err != nil {
			t.Fatal(err)
		}
		if sum := sha256.Sum256(small); hex.EncodeToString(sum[:]) != test.want {
			t.Errorf("%d x %d pixels become something else than in Pillow", test.width, test.height)
		}
	}
}

func TestAPictureThatIsNoneIsRefused(t *testing.T) {
	t.Parallel()
	black := func(int, int) color.RGBA { return color.RGBA{A: 255} }
	whole := pngOf(t, 40, 40, black)
	for name, contents := range map[string][]byte{
		"empty": nil, "text": []byte("no picture"), "cut off": whole[:len(whole)/2], "too large": pngOf(t, largestPreview+1, 1, black),
	} {
		if _, err := shrink(contents); !errors.Is(err, ErrPicture) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The numbers are those of the tokenizer that comes with the model.
func TestATextBecomesTheNumbersThatTheModelKnows(t *testing.T) {
	t.Parallel()
	for text, want := range map[string][]int32{
		"mountain hut in snow":               {53074, 43309, 575, 8529},
		"Zażółć gęślą jaźń":                  {1438, 235558, 19121, 235680, 583, 235508, 235606, 64386, 4469, 236760, 236053},
		"zachód słońca nad jeziorem":         {99446, 19260, 181382, 557, 15909, 1957, 16082, 5141},
		"dzieci bawiące się na śniegu":       {34179, 18370, 518, 26934, 235524, 532, 6687, 1584, 178165, 1599},
		"z\u0307o\u0301łta ło\u0301dz\u0301": {235558, 19121, 516, 31496, 147167}, // Accents of their own, as macOS writes them.
		`  My_CAT, "asleep"!  `:              {1723, 4401, 30702},
		"京都の桜 🌸":                             {41695, 235372, 238180, 233958},
		"a\U0001fae8b":                       {235250, 457, 376, 388, 385, 235268}, // A sign that the vocabulary does not have.
		"...":                                {},
		strings.Repeat("snow ", 80):          slices.Concat([]int32{35514}, slices.Repeat([]int32{8529}, 62)),
	} {
		var numbers [textPieces]int32
		copy(numbers[:], append(want, endOfText))
		if got := numbersOf(text); got != numbers {
			t.Errorf("%q becomes %v, want %v", text, got, numbers)
		}
	}
}
