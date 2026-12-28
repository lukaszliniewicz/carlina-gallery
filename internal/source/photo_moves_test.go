//go:build linux

package source

import (
	"slices"
	"strings"
	"testing"
)

func TestWhatBelongsTogether(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ files, chosen, want string }{
		"a photo alone":                          {"a.jpg b.jpg a.txt a.json aa.xmp", "a.jpg", "a.jpg"},
		"RAW with JPEG":                          {"a.CR2 a.JPG", "a.JPG", "a.CR2 a.JPG"},
		"JPEG with RAW":                          {"a.cr2 a.jpg a.png", "a.cr2", "a.cr2 a.jpg"},
		"RAW with HEIF":                          {"a.dng a.heic", "a.heic", "a.dng a.heic"},
		"a PNG with the name of a pair":          {"a.cr2 a.jpg a.png", "a.png", "a.png"},
		"two photos with one name":               {"a.heic a.jpg", "a.jpg", "a.jpg"},
		"what is written about it":               {"a.jpg a.jpg.xmp a.xmp a.AAE a.png.xmp", "a.jpg", "a.AAE a.jpg a.jpg.xmp a.xmp"},
		"what is written about two":              {"a.jpg a.png a.jpg.xmp a.png.xmp a.xmp", "a.jpg", "a.jpg a.jpg.xmp"},
		"both of them":                           {"a.jpg a.png a.jpg.xmp a.png.xmp a.xmp", "a.jpg a.png", "a.jpg a.jpg.xmp a.png a.png.xmp a.xmp"},
		"a pair with all that is written":        {"a.cr2 a.jpg a.cr2.xmp a.jpg.xmp a.xmp", "a.jpg", "a.cr2 a.cr2.xmp a.jpg a.jpg.xmp a.xmp"},
		"a Live Photo":                           {"a.HEIC a.MOV", "a.HEIC", "a.HEIC a.MOV"},
		"a film with the name of a PNG":          {"a.png a.mov", "a.png", "a.png"},
		"a film with the name of two photos":     {"a.heic a.jpg a.mov", "a.jpg", "a.jpg"},
		"a photo whose name ends like a sidecar": {"a.xmp.jpg a.xmp a.jpg", "a.xmp.jpg", "a.xmp.jpg"},
	} {
		byStem, chosen := map[string][]string{}, map[string]bool{}
		for _, file := range strings.Fields(test.files) {
			byStem[stemOf(file)] = append(byStem[stemOf(file)], file)
		}
		for _, file := range strings.Fields(test.chosen) {
			chosen[file] = true
		}
		got := partsOf(stemOf(strings.Fields(test.chosen)[0]), byStem, chosen)
		slices.Sort(got)
		if want := strings.Fields(test.want); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}
