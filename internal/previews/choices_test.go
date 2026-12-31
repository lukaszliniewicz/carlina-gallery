package previews

import (
	"fmt"
	"math"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

func TestMorePhotosAtATimeGainLessAndLess(t *testing.T) {
	t.Parallel()
	for _, searchFaces := range []bool{false, true} {
		if one := gain(1, searchFaces); one != 1 || gain(0.5, searchFaces) != 1 {
			t.Errorf("one photo at a time: %f", one)
		}
		for atOnce := 1.0; atOnce < 6; atOnce++ {
			now, more := gain(atOnce, searchFaces), gain(atOnce+1, searchFaces)
			if more <= now || more-now > 1 {
				t.Errorf("%.0f at a time gain %f, and one more %f", atOnce, now, more)
			}
		}
		if six, many := gain(6, searchFaces), gain(64, searchFaces); six != many {
			t.Errorf("6 at a time gain %f, and 64, which nobody has measured, %f", six, many)
		}
	}
	if gain(3, true) >= gain(3, false) {
		t.Error("the search for faces takes no time")
	}
}

// Every size of every choice needs its number, or else it would count as nothing.
func TestTheUsualSizesAreComplete(t *testing.T) {
	t.Parallel()
	for _, format := range media.PreviewFormats {
		for _, quality := range media.Qualities {
			for _, size := range []media.PreviewSize{media.PreviewSmall, media.PreviewMedium, media.PreviewLarge} {
				encoding := media.PreviewEncoding{Format: format, Quality: quality}
				if usualBytes[encoding.For(size)][size] == 0 {
					t.Errorf("%s as %s in %s: no number", size, format, quality)
				}
			}
		}
	}
}

// Next to a measured quality, the estimate must not jump.
func TestTheSizeForAnOwnNumberLiesBetweenItsNeighbours(t *testing.T) {
	t.Parallel()
	for _, format := range media.PreviewFormats {
		for _, quality := range media.Qualities {
			named := media.PreviewEncoding{Format: format, Quality: quality}
			own := media.PreviewEncoding{Format: format, Quality: media.PreviewQuality(fmt.Sprintf("q%d", named.EncoderQuality()))}
			if one, other := usual(named, media.PreviewLarge), usual(own, media.PreviewLarge); math.Abs(one-other) > 1 {
				t.Errorf("%v takes %.0f, and %v %.0f", named, one, own, other)
			}
		}
		for _, size := range []media.PreviewSize{media.PreviewSmall, media.PreviewMedium, media.PreviewLarge} {
			before := 0.0
			for number := media.LowestQuality; number <= media.HighestQuality; number++ {
				own := media.PreviewEncoding{Format: format, Quality: media.PreviewQuality(fmt.Sprintf("q%d", number))}
				bytes := usual(own, size)
				if bytes < before || size == media.PreviewLarge && bytes == before {
					t.Errorf("%s, %v takes %.0f, and one less %.0f", size, own, bytes, before)
				}
				before = bytes
			}
		}
	}
}
