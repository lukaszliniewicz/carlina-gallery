// Package photodetails reads what cameras and photo programs have written into
// the file of a photo: the camera and its settings, the place, and the words,
// keywords and rating that somebody gave the photo in another program.
//
// Everything in a file comes from strangers. The package reads only the fields
// it knows, limits how long and how many they are, and leaves out what makes no
// sense. It has no errors: a photo with broken details is still a photo.
package photodetails

import (
	"bytes"
	"io"
	"math"
	"strings"
)

// Details are the facts about one version of a file. Everything can be missing.
type Details struct {
	CameraMake      string
	CameraModel     string
	Lens            string
	FocalLength     *float64 // mm
	FocalLength35mm *int     // mm
	Aperture        *float64 // f-number
	ExposureSeconds *float64
	ISO             *int
	FlashFired      *bool
	Software        string
	Title           string
	Description     string
	Creator         string
	Copyright       string
	// Rating is 0 to 5, or -1 for a photo that somebody has rejected.
	Rating *int
	// Keywords are paths from the general to the particular, such as "Places",
	// "Berlin". Most have only one part.
	Keywords [][]string
	Location *Location
	// MentionsPlace says that the file has coordinates in it. Other programs may be
	// able to read them, even if they make no sense here and Location is missing.
	MentionsPlace bool
}

// Location is where the camera was. Altitude and direction can be missing.
type Location struct {
	Latitude  float64
	Longitude float64
	AltitudeM *float64 // above the sea
	Direction *float64 // degrees from north
}

const (
	maximumBlock       = 1 << 20 // bytes of one block of metadata
	maximumName        = 200     // characters of a camera, a lens or a person
	maximumTitle       = 500
	maximumDescription = 10_000
	maximumKeywords    = 200
	maximumKeyword     = 100 // characters of one part
	maximumLevels      = 8
)

// Blocks are the parts of a file that hold its details, as image libraries
// hand them out.
type Blocks struct {
	EXIF []byte
	XMP  []byte
	IPTC []byte
}

// Read puts together what the blocks say. If they disagree, the most recent
// standard counts: XMP, then IPTC, then EXIF. Programs that know XMP write it
// last, and its text has a known encoding. The settings of the camera are taken
// from EXIF first, because the camera itself wrote them there.
func Read(blocks Blocks) Details {
	var exif exifFields
	if tags := newTIFF(bytes.NewReader(withoutPrefix(blocks.EXIF, "Exif\x00\x00")), 0); tags != nil {
		exif = tags.fields()
	}
	return combine(exif, readXMP(blocks.XMP), readIPTC(blocks.IPTC))
}

// ReadFile reads the details of a TIFF or of a file from a camera, which are not
// opened by an image library for this.
func ReadFile(file io.ReaderAt, size int64) Details {
	exif, xmp, iptc := readContainer(file, size)
	return combine(exif, readXMP(xmp), readIPTC(iptc))
}

func combine(exif exifFields, xmp xmpFields, iptc iptcFields) Details {
	details := exif.camera
	if details.Location == nil {
		details.Location = xmp.location
	}
	details.MentionsPlace = details.MentionsPlace || xmp.mentionsPlace
	details.Lens = first(maximumName, exif.camera.Lens, xmp.lens)
	details.Title = first(maximumTitle, xmp.title, iptc.title, exif.title)
	details.Description = first(maximumDescription, xmp.description, iptc.description, exif.description)
	details.Creator = first(maximumName, xmp.creator, iptc.creator, exif.creator)
	details.Copyright = first(maximumTitle, xmp.copyright, iptc.copyright, exif.copyright)
	details.Rating = exif.rating
	if xmp.rating != nil {
		details.Rating = xmp.rating
	}
	details.Keywords = cleanKeywords(xmp.keywords, iptc.keywords, exif.keywords)
	return details
}

// Name makes the name of a camera or lens that another program read fit for use.
func Name(text string) string { return clean(text, maximumName) }

// first returns the first text that says something.
func first(limit int, texts ...string) string {
	for _, text := range texts {
		if text = clean(text, limit); text != "" {
			return text
		}
	}
	return ""
}

// cleanKeywords joins the keywords of all blocks. A program that writes "Places,
// Berlin" as a path also writes its last part, or every part, as plain keywords.
// Those say nothing new.
func cleanKeywords(sources ...[][]string) [][]string {
	var result [][]string
	seen, parts := map[string]bool{}, map[string]bool{}
	for _, onlyPaths := range []bool{true, false} {
		for _, source := range sources {
			for _, keyword := range source {
				path := make([]string, 0, len(keyword))
				for _, part := range keyword {
					if part = clean(part, maximumKeyword); part != "" && len(path) < maximumLevels {
						path = append(path, part)
					}
				}
				key := strings.ToLower(strings.Join(path, "\x00"))
				if len(path) == 0 || (len(path) > 1) != onlyPaths || seen[key] || parts[key] || len(result) == maximumKeywords {
					continue
				}
				seen[key] = true
				if onlyPaths {
					for _, part := range path {
						parts[strings.ToLower(part)] = true
					}
				}
				result = append(result, path)
			}
		}
	}
	return result
}

// positive returns a number that makes sense, or nothing.
func positive(value, maximum float64) *float64 {
	if math.IsNaN(value) || value <= 0 || value > maximum {
		return nil
	}
	return &value
}

func withoutPrefix(block []byte, prefix string) []byte {
	if len(block) > maximumBlock {
		return nil
	}
	return bytes.TrimPrefix(block, []byte(prefix))
}
