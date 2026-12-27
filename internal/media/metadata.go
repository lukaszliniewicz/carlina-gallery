package media

import (
	"regexp"
	"strconv"
	"time"
)

const (
	fieldDateTimeOriginal   = "exif-ifd2-DateTimeOriginal"
	fieldOffsetTimeOriginal = "exif-ifd2-OffsetTimeOriginal"
	fieldSubSecTimeOriginal = "exif-ifd2-SubSecTimeOriginal"
	fieldRawLens            = "raw-lens"

	warningDateTime = "capture_datetime_invalid"
	warningOffset   = "capture_offset_invalid"
)

var (
	allowlistedMetadataFields = []string{
		fieldDateTimeOriginal,
		fieldOffsetTimeOriginal,
		fieldSubSecTimeOriginal,
		fieldRawLens,
	}
	dateTimeOriginalPattern = regexp.MustCompile(`^\s*(\d{4}:\d{2}:\d{2} \d{2}:\d{2}:\d{2})(\s|\(|$)`)
	offsetOriginalPattern   = regexp.MustCompile(`^\s*([+-])(\d{2}):(\d{2})(\s|\(|$)`)
	subsecondPattern        = regexp.MustCompile(`^\s*(\d{1,18})(\s|\(|$)`)
)

type metadataValues map[string]string

// parseCaptureMetadata returns what the clock of the camera showed, and how many
// minutes it was ahead of UTC if the camera has written that down.
func parseCaptureMetadata(values metadataValues) (clock *time.Time, offset *int16, warnings []string) {
	raw, present := values[fieldDateTimeOriginal]
	if !present {
		return nil, nil, nil
	}
	match := dateTimeOriginalPattern.FindStringSubmatch(raw)
	if match == nil {
		return nil, nil, []string{warningDateTime}
	}
	local, err := time.ParseInLocation("2006:01:02 15:04:05", match[1], time.UTC)
	// Cameras whose clock was never set write years like 0001.
	if err != nil || local.Year() < 1900 || local.Year() > 2200 {
		return nil, nil, []string{warningDateTime}
	}
	if subsecond, found := values[fieldSubSecTimeOriginal]; found {
		if fraction := subsecondPattern.FindStringSubmatch(subsecond); fraction == nil {
			warnings = append(warnings, "capture_subsecond_invalid")
		} else {
			digits := (fraction[1] + "00000000")[:9]
			nanoseconds, _ := strconv.Atoi(digits)
			local = local.Add(time.Duration(nanoseconds))
		}
	}
	rawOffset, present := values[fieldOffsetTimeOriginal]
	if !present {
		return &local, nil, warnings
	}
	match = offsetOriginalPattern.FindStringSubmatch(rawOffset)
	if match == nil {
		return &local, nil, append(warnings, warningOffset)
	}
	hours, _ := strconv.Atoi(match[2])
	minutes, _ := strconv.Atoi(match[3])
	total := int16(hours*60 + minutes)
	if minutes > 59 || total > 14*60 {
		return &local, nil, append(warnings, warningOffset)
	}
	if match[1] == "-" {
		total = -total
	}
	return &local, &total, warnings
}
