package photodetails

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"slices"
	"strings"
)

// The numbers of the fields that are read.
const (
	tagDescription  = 0x010e
	tagMake         = 0x010f
	tagModel        = 0x0110
	tagSoftware     = 0x0131
	tagArtist       = 0x013b
	tagXMP          = 0x02bc
	tagRating       = 0x4746
	tagCopyright    = 0x8298
	tagExposure     = 0x829a
	tagAperture     = 0x829d
	tagIPTC         = 0x83bb
	tagEXIF         = 0x8769
	tagGPS          = 0x8825
	tagISO          = 0x8827
	tagHighISO      = 0x8832
	tagShutterSpeed = 0x9201
	tagApertureAPEX = 0x9202
	tagFlash        = 0x9209
	tagFocalLength  = 0x920a
	tagWinTitle     = 0x9c9b
	tagWinComment   = 0x9c9c
	tagWinAuthor    = 0x9c9d
	tagWinKeywords  = 0x9c9e
	tagFocalLength3 = 0xa405
	tagLens         = 0xa434

	tagPanasonicJPEG = 0x002e

	tagLatitudeRef  = 1
	tagLatitude     = 2
	tagLongitudeRef = 3
	tagLongitude    = 4
	tagAltitudeRef  = 5
	tagAltitude     = 6
	tagDirection    = 17
)

const (
	maximumFields = 1000      // in one directory
	maximumField  = 64 * 1024 // bytes, except for the blocks of XMP and IPTC
)

// tiff is the structure that holds EXIF, and in which most cameras write their
// own files too: directories of numbered fields.
type tiff struct {
	file  io.ReaderAt
	base  int64 // where the offsets in the file count from
	order binary.ByteOrder
	start uint32 // the first directory
}

type tiffField struct {
	kind  uint16
	count uint32
	value [4]byte // or the offset of the value
}

type exifFields struct {
	camera                                 Details
	title, description, creator, copyright string
	rating                                 *int
	keywords                               [][]string
}

// newTIFF returns nothing if there is no such structure. Cameras of Olympus and
// Panasonic write other signatures.
func newTIFF(file io.ReaderAt, base int64) *tiff {
	var header [8]byte
	if _, err := file.ReadAt(header[:], base); err != nil {
		return nil
	}
	tags := &tiff{file: file, base: base, order: binary.LittleEndian}
	switch string(header[:4]) {
	case "II*\x00", "IIRO", "IIRS", "IIU\x00":
	case "MM\x00*", "MMOR":
		tags.order = binary.BigEndian
	default:
		return nil
	}
	tags.start = tags.order.Uint32(header[4:])
	return tags
}

// directory reads the fields of one directory. A damaged one has none.
func (tags *tiff) directory(offset uint32) map[uint16]tiffField {
	var count [2]byte
	if _, err := tags.file.ReadAt(count[:], tags.base+int64(offset)); offset == 0 || err != nil {
		return nil
	}
	entries := make([]byte, 12*min(int(tags.order.Uint16(count[:])), maximumFields))
	read, _ := tags.file.ReadAt(entries, tags.base+int64(offset)+2)
	fields := make(map[uint16]tiffField)
	for entry := entries[:read-read%12]; len(entry) > 0; entry = entry[12:] {
		number := tags.order.Uint16(entry)
		if _, twice := fields[number]; twice {
			continue
		}
		field := tiffField{kind: tags.order.Uint16(entry[2:]), count: tags.order.Uint32(entry[4:])}
		copy(field.value[:], entry[8:12])
		fields[number] = field
	}
	return fields
}

// bytes returns the value of a field, or nothing if it is longer than limit.
func (tags *tiff) bytes(field tiffField, limit int64) []byte {
	sizes := [...]int64{1: 1, 2: 1, 3: 2, 4: 4, 5: 8, 6: 1, 7: 1, 8: 2, 9: 4, 10: 8, 11: 4, 12: 8, 13: 4}
	if int(field.kind) >= len(sizes) || field.count == 0 {
		return nil
	}
	length := sizes[field.kind] * int64(field.count)
	if length == 0 || length > limit {
		return nil
	}
	if length <= 4 {
		return field.value[:length]
	}
	value := make([]byte, length)
	if _, err := tags.file.ReadAt(value, tags.base+int64(tags.order.Uint32(field.value[:]))); err != nil {
		return nil
	}
	return value
}

func (tags *tiff) text(field tiffField) string {
	value, _, _ := bytes.Cut(tags.bytes(field, maximumField), []byte{0})
	return decode(value)
}

// numbers returns the values of a field. A fraction without a denominator is
// not a number.
func (tags *tiff) numbers(field tiffField) []float64 {
	value := tags.bytes(field, 64)
	numbers := make([]float64, 0, 4)
	for len(value) > 0 {
		var size int
		var number float64
		switch field.kind {
		case 1:
			size, number = 1, float64(value[0])
		case 3:
			size, number = 2, float64(tags.order.Uint16(value))
		case 4:
			size, number = 4, float64(tags.order.Uint32(value))
		case 5:
			size, number = 8, float64(tags.order.Uint32(value))/float64(tags.order.Uint32(value[4:]))
		case 9:
			size, number = 4, float64(int32(tags.order.Uint32(value)))
		case 10:
			size, number = 8, float64(int32(tags.order.Uint32(value)))/float64(int32(tags.order.Uint32(value[4:])))
		default:
			return nil
		}
		numbers, value = append(numbers, number), value[size:]
	}
	return numbers
}

func (tags *tiff) number(field tiffField) float64 {
	if numbers := tags.numbers(field); len(numbers) > 0 {
		return numbers[0]
	}
	return math.NaN()
}

func (tags *tiff) offset(field tiffField) uint32 {
	if field.kind != 4 && field.kind != 13 {
		return 0
	}
	return tags.order.Uint32(field.value[:])
}

func (tags *tiff) fields() exifFields {
	main := tags.directory(tags.start)
	settings := main // The RAW files of some phones have everything in one directory.
	if main[tagEXIF].count > 0 {
		settings = tags.directory(tags.offset(main[tagEXIF]))
	}
	return joinEXIF(
		tags.mainFields(main),
		tags.cameraFields(settings),
		tags.placeFields(tags.directory(tags.offset(main[tagGPS]))))
}

// joinEXIF puts together what the three directories say, which some files keep
// apart.
func joinEXIF(result exifFields, settings, place Details) exifFields {
	settings.CameraMake, settings.CameraModel = result.camera.CameraMake, result.camera.CameraModel
	settings.Software = result.camera.Software
	settings.Location, settings.MentionsPlace = place.Location, place.MentionsPlace
	result.camera = settings
	return result
}

func (tags *tiff) mainFields(main map[uint16]tiffField) exifFields {
	windows := func(number uint16) string { return decodeUTF16(tags.bytes(main[number], maximumField)) }
	result := exifFields{
		title:       windows(tagWinTitle),
		description: first(maximumDescription, withoutDefault(tags.text(main[tagDescription])), windows(tagWinComment)),
		creator:     first(maximumName, tags.text(main[tagArtist]), windows(tagWinAuthor)),
		copyright:   tags.text(main[tagCopyright]),
	}
	result.camera.CameraMake = clean(tags.text(main[tagMake]), maximumName)
	result.camera.CameraModel = clean(tags.text(main[tagModel]), maximumName)
	result.camera.Software = clean(tags.text(main[tagSoftware]), maximumName)
	if rating := tags.number(main[tagRating]); rating >= 0 && rating <= 5 {
		stars := int(rating)
		result.rating = &stars
	}
	for keyword := range strings.SplitSeq(windows(tagWinKeywords), ";") {
		result.keywords = append(result.keywords, []string{keyword})
	}
	return result
}

// withoutDefault drops what some cameras write as the description of every photo.
func withoutDefault(description string) string {
	switch strings.TrimSpace(description) {
	case "OLYMPUS DIGITAL CAMERA", "SONY DSC", "MINOLTA DIGITAL CAMERA", "KONICA MINOLTA DIGITAL CAMERA", "SAMSUNG", "DCIM":
		return ""
	}
	return description
}

func (tags *tiff) cameraFields(settings map[uint16]tiffField) (details Details) {
	details.ExposureSeconds = positive(tags.number(settings[tagExposure]), 1e6)
	if details.ExposureSeconds == nil {
		details.ExposureSeconds = positive(math.Exp2(-tags.number(settings[tagShutterSpeed])), 1e6)
	}
	details.Aperture = positive(tags.number(settings[tagAperture]), 1000)
	if details.Aperture == nil {
		details.Aperture = positive(math.Exp2(tags.number(settings[tagApertureAPEX])/2), 1000)
	}
	details.FocalLength = positive(tags.number(settings[tagFocalLength]), 100_000)
	details.FocalLength35mm = whole(positive(tags.number(settings[tagFocalLength3]), 100_000))
	// The first field for the ISO value ends at 65535.
	iso := tags.number(settings[tagISO])
	if high := tags.number(settings[tagHighISO]); iso == math.MaxUint16 && high > iso {
		iso = high
	}
	details.ISO = whole(positive(iso, 10_000_000))
	if flash := tags.number(settings[tagFlash]); !math.IsNaN(flash) {
		fired := int(flash)&1 != 0
		details.FlashFired = &fired
	}
	details.Lens = clean(tags.text(settings[tagLens]), maximumName)
	return details
}

func whole(value *float64) *int {
	if value == nil {
		return nil
	}
	number := int(math.Round(*value))
	return &number
}

func (tags *tiff) placeFields(place map[uint16]tiffField) Details {
	mentions := func(field tiffField) bool {
		numbers := tags.numbers(field)
		return field.count > 0 && (len(numbers) == 0 || slices.ContainsFunc(numbers, func(number float64) bool { return number > 0 }))
	}
	return Details{Location: tags.location(place), MentionsPlace: mentions(place[tagLatitude]) || mentions(place[tagLongitude])}
}

func (tags *tiff) location(place map[uint16]tiffField) *Location {
	latitude, known := tags.coordinate(place[tagLatitude], place[tagLatitudeRef], "N", "S", 90)
	longitude, both := tags.coordinate(place[tagLongitude], place[tagLongitudeRef], "E", "W", 180)
	// Receivers without a signal write zero for both.
	if !known || !both || latitude == 0 && longitude == 0 {
		return nil
	}
	location := &Location{Latitude: latitude, Longitude: longitude}
	if altitude := tags.number(place[tagAltitude]); altitude >= 0 && altitude <= 100_000 {
		switch reference := tags.number(place[tagAltitudeRef]); {
		case reference == 1 || reference == 3: // below the ellipsoid, or below the sea
			location.AltitudeM = new(-altitude)
		case math.IsNaN(reference) || reference == 0 || reference == 2:
			location.AltitudeM = &altitude
		}
	}
	if direction := tags.number(place[tagDirection]); direction >= 0 && direction <= 360 {
		direction = math.Mod(direction, 360)
		location.Direction = &direction
	}
	return location
}

// coordinate reads degrees, minutes and seconds.
func (tags *tiff) coordinate(field, reference tiffField, positive, negative string, maximum float64) (float64, bool) {
	parts := tags.numbers(field)
	if len(parts) != 3 {
		return 0, false
	}
	// Phones that write fractions of a minute leave the seconds without a value.
	if math.IsNaN(parts[2]) {
		parts[2] = 0
	}
	degrees := parts[0] + parts[1]/60 + parts[2]/3600
	if slices.Min(parts) < 0 || parts[1] >= 60 || parts[2] >= 60 || !(degrees >= 0 && degrees <= maximum) {
		return 0, false
	}
	switch strings.ToUpper(strings.TrimSpace(tags.text(reference))) {
	case positive:
		return degrees, true
	case negative:
		return -degrees, true
	}
	return 0, false
}
