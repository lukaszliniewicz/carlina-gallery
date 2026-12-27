package media

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	fieldDateTimeOriginal     = "exif-ifd2-DateTimeOriginal"
	fieldOffsetTimeOriginal   = "exif-ifd2-OffsetTimeOriginal"
	fieldSubSecTimeOriginal   = "exif-ifd2-SubSecTimeOriginal"
	fieldGPSLatitude          = "exif-ifd3-GPSLatitude"
	fieldGPSLatitudeRef       = "exif-ifd3-GPSLatitudeRef"
	fieldGPSLongitude         = "exif-ifd3-GPSLongitude"
	fieldGPSLongitudeRef      = "exif-ifd3-GPSLongitudeRef"
	fieldGPSAltitude          = "exif-ifd3-GPSAltitude"
	fieldGPSAltitudeRef       = "exif-ifd3-GPSAltitudeRef"
	fieldGPSImgDirection      = "exif-ifd3-GPSImgDirection"
	fieldGPSHPositioningError = "exif-ifd3-GPSHPositioningError"
)

var (
	allowlistedMetadataFields = []string{
		fieldDateTimeOriginal,
		fieldOffsetTimeOriginal,
		fieldSubSecTimeOriginal,
		fieldGPSLatitude,
		fieldGPSLatitudeRef,
		fieldGPSLongitude,
		fieldGPSLongitudeRef,
		fieldGPSAltitude,
		fieldGPSAltitudeRef,
		fieldGPSImgDirection,
		fieldGPSHPositioningError,
	}
	dateTimeOriginalPattern = regexp.MustCompile(`^\s*(\d{4}:\d{2}:\d{2} \d{2}:\d{2}:\d{2})(\s|\(|$)`)
	offsetOriginalPattern   = regexp.MustCompile(`^\s*([+-])(\d{2}):(\d{2})(\s|\(|$)`)
	subsecondPattern        = regexp.MustCompile(`^\s*(\d{1,18})(\s|\(|$)`)
	rationalPattern         = regexp.MustCompile(`[-+]?\d+(?:\.\d+)?(?:/[-+]?\d+(?:\.\d+)?)?`)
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

func parseLocationMetadata(values metadataValues) (*Location, []string) {
	coordinateFields := []string{fieldGPSLatitude, fieldGPSLatitudeRef, fieldGPSLongitude, fieldGPSLongitudeRef}
	present := 0
	for _, field := range coordinateFields {
		if _, found := values[field]; found {
			present++
		}
	}
	if present == 0 {
		return nil, nil
	}
	if present != len(coordinateFields) {
		return nil, []string{"gps_incomplete"}
	}

	latitude, ok := parseDMS(values[fieldGPSLatitude], values[fieldGPSLatitudeRef], 90, "NS")
	if !ok {
		return nil, []string{"gps_invalid"}
	}
	longitude, ok := parseDMS(values[fieldGPSLongitude], values[fieldGPSLongitudeRef], 180, "EW")
	if !ok {
		return nil, []string{"gps_invalid"}
	}
	location := &Location{Latitude: latitude, Longitude: longitude}
	warnings := make([]string, 0, 3)

	if raw, found := values[fieldGPSAltitude]; found {
		altitude, valid := parseFirstRational(raw)
		if !valid || altitude < 0 || altitude > 100_000 {
			warnings = append(warnings, "gps_altitude_invalid")
		} else {
			altitudeValid := true
			if reference, referenceFound := values[fieldGPSAltitudeRef]; referenceFound {
				belowSeaLevel, referenceValid := parseAltitudeReference(reference)
				if !referenceValid {
					warnings = append(warnings, "gps_altitude_ref_invalid")
					altitudeValid = false
				} else if belowSeaLevel {
					altitude = -altitude
				}
			}
			if altitudeValid && altitude >= -20_000 && altitude <= 100_000 {
				location.AltitudeMeters = floatPointer(altitude)
			}
		}
	}
	if raw, found := values[fieldGPSImgDirection]; found {
		direction, valid := parseFirstRational(raw)
		if !valid || direction < 0 || direction >= 360 {
			warnings = append(warnings, "gps_direction_invalid")
		} else {
			location.DirectionDeg = floatPointer(direction)
		}
	}
	if raw, found := values[fieldGPSHPositioningError]; found {
		accuracy, valid := parseFirstRational(raw)
		if !valid || accuracy < 0 || accuracy > 10_000_000 {
			warnings = append(warnings, "gps_accuracy_invalid")
		} else {
			location.AccuracyMeters = floatPointer(accuracy)
		}
	}
	return location, warnings
}

func parseDMS(raw, rawReference string, maximumDegrees float64, references string) (float64, bool) {
	parts := strings.SplitN(raw, "(", 2)
	components := rationalPattern.FindAllString(parts[0], -1)
	if len(components) < 3 {
		return 0, false
	}
	degrees, validDegrees := parseRational(components[0])
	minutes, validMinutes := parseRational(components[1])
	seconds, validSeconds := parseRational(components[2])
	if !validDegrees || !validMinutes || !validSeconds || degrees < 0 || minutes < 0 || seconds < 0 ||
		minutes >= 60 || seconds >= 60 || degrees > maximumDegrees ||
		(degrees == maximumDegrees && (minutes != 0 || seconds != 0)) {
		return 0, false
	}
	referenceFields := strings.Fields(rawReference)
	if len(referenceFields) == 0 {
		return 0, false
	}
	reference := strings.ToUpper(referenceFields[0])
	if len(reference) != 1 || !strings.Contains(references, reference) {
		return 0, false
	}
	decimal := degrees + minutes/60 + seconds/3600
	if reference == "S" || reference == "W" {
		decimal = -decimal
	}
	if math.IsNaN(decimal) || math.IsInf(decimal, 0) {
		return 0, false
	}
	return decimal, true
}

func parseFirstRational(raw string) (float64, bool) {
	prefix := strings.SplitN(raw, "(", 2)[0]
	component := rationalPattern.FindString(prefix)
	if component == "" {
		return 0, false
	}
	return parseRational(component)
}

func parseAltitudeReference(raw string) (bool, bool) {
	prefix := strings.ToLower(strings.TrimSpace(strings.SplitN(raw, "(", 2)[0]))
	switch prefix {
	case "sea level", "above sea level":
		return false, true
	case "below sea level":
		return true, true
	}
	value, valid := parseFirstRational(raw)
	if !valid || (value != 0 && value != 1) {
		return false, false
	}
	return value == 1, true
}

func parseRational(raw string) (float64, bool) {
	parts := strings.Split(raw, "/")
	if len(parts) > 2 {
		return 0, false
	}
	numerator, err := strconv.ParseFloat(parts[0], 64)
	if err != nil {
		return 0, false
	}
	value := numerator
	if len(parts) == 2 {
		denominator, denominatorErr := strconv.ParseFloat(parts[1], 64)
		if denominatorErr != nil || denominator == 0 {
			return 0, false
		}
		value /= denominator
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return value, true
}

func floatPointer(value float64) *float64 { return &value }
