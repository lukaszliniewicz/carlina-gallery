package media

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	fieldDateTimeOriginal   = "exif-ifd2-DateTimeOriginal"
	fieldOffsetTimeOriginal = "exif-ifd2-OffsetTimeOriginal"
	fieldSubSecTimeOriginal = "exif-ifd2-SubSecTimeOriginal"
	fieldRawLens            = "raw-lens"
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

func parseCaptureMetadata(values metadataValues) (*CaptureDateCandidate, []string) {
	raw, present := values[fieldDateTimeOriginal]
	if !present {
		return nil, nil
	}
	match := dateTimeOriginalPattern.FindStringSubmatch(raw)
	if match == nil {
		return &CaptureDateCandidate{
			RuleVersion:   CaptureDateRuleEXIFOriginalV1,
			Status:        CaptureDateStatusRejected,
			RejectionCode: CaptureDateRejectionDateTimeInvalid,
		}, []string{CaptureDateRejectionDateTimeInvalid}
	}
	local, err := time.ParseInLocation("2006:01:02 15:04:05", match[1], time.UTC)
	// Cameras whose clock was never set write years like 0001.
	if err != nil || local.Year() < 1900 || local.Year() > 2200 {
		return &CaptureDateCandidate{
			RuleVersion:   CaptureDateRuleEXIFOriginalV1,
			Status:        CaptureDateStatusRejected,
			RejectionCode: CaptureDateRejectionDateTimeInvalid,
		}, []string{CaptureDateRejectionDateTimeInvalid}
	}
	warnings := make([]string, 0, 2)
	if subsecond, found := values[fieldSubSecTimeOriginal]; found {
		fraction := subsecondPattern.FindStringSubmatch(subsecond)
		if fraction == nil {
			warnings = append(warnings, "capture_subsecond_invalid")
		} else {
			digits := fraction[1]
			if len(digits) > 9 {
				digits = digits[:9]
			}
			digits += strings.Repeat("0", 9-len(digits))
			nanoseconds, parseErr := strconv.Atoi(digits)
			if parseErr != nil {
				warnings = append(warnings, "capture_subsecond_invalid")
			} else {
				local = local.Add(time.Duration(nanoseconds))
			}
		}
	}
	localCopy := local

	rawOffset, present := values[fieldOffsetTimeOriginal]
	if !present {
		return &CaptureDateCandidate{
			RuleVersion:   CaptureDateRuleEXIFOriginalV1,
			Status:        CaptureDateStatusUnresolvedLocal,
			CapturedLocal: &localCopy,
		}, warnings
	}
	match = offsetOriginalPattern.FindStringSubmatch(rawOffset)
	if match == nil {
		return &CaptureDateCandidate{
			RuleVersion:   CaptureDateRuleEXIFOriginalV1,
			Status:        CaptureDateStatusUnresolvedLocal,
			CapturedLocal: &localCopy,
			RejectionCode: CaptureDateRejectionOffsetInvalid,
		}, append(warnings, CaptureDateRejectionOffsetInvalid)
	}
	hours, hoursErr := strconv.Atoi(match[2])
	minutes, minutesErr := strconv.Atoi(match[3])
	if hoursErr != nil || minutesErr != nil || minutes > 59 || hours > 14 || (hours == 14 && minutes != 0) {
		return &CaptureDateCandidate{
			RuleVersion:   CaptureDateRuleEXIFOriginalV1,
			Status:        CaptureDateStatusUnresolvedLocal,
			CapturedLocal: &localCopy,
			RejectionCode: CaptureDateRejectionOffsetInvalid,
		}, append(warnings, CaptureDateRejectionOffsetInvalid)
	}
	offsetValue := hours*60 + minutes
	if match[1] == "-" {
		offsetValue = -offsetValue
	}
	offset := int16(offsetValue)
	zone := time.FixedZone("EXIF", offsetValue*60)
	withZone := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), local.Second(), local.Nanosecond(), zone)
	utc := withZone.UTC()
	return &CaptureDateCandidate{
		RuleVersion:   CaptureDateRuleEXIFOriginalV1,
		Status:        CaptureDateStatusResolved,
		CapturedLocal: &localCopy,
		ResolvedAt:    &utc,
		OffsetMinutes: &offset,
	}, warnings
}
