// Package capturedate derives conservative, provenance-safe date candidates
// from source filenames. It never returns the matched text or filename.
package capturedate

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const maximumFilenameBytes = 1024

// Precision records the meaningful granularity of a filename candidate.
// The timestamp is always a wall time; UTC is used only as a Go carrier
// location before PostgreSQL stores it in a timestamp-without-time-zone field.
type Precision string

const (
	PrecisionDay    Precision = "day"
	PrecisionSecond Precision = "second"
)

// Candidate is the bounded, normalized outcome of filename-date-v1. It
// intentionally does not include matched source text, a basename, or a path.
type Candidate struct {
	CapturedLocal time.Time
	Precision     Precision
}

// FilenameV1 returns one unambiguous valid candidate from a basename. It
// accepts only full ASCII calendar tokens with non-alphanumeric boundaries;
// malformed full timestamps suppress their date prefix rather than silently
// degrading it to a less-specific candidate.
func FilenameV1(filename string) *Candidate {
	if !utf8.ValidString(filename) || len(filename) == 0 || len(filename) > maximumFilenameBytes || hasControl(filename) {
		return nil
	}
	base := basenameWithoutFinalExtension(filename)
	if base == "" {
		return nil
	}

	var candidate *Candidate
	for index := 0; index < len(base); {
		if base[index] < '0' || base[index] > '9' || !hasLeftBoundary(base, index) {
			index++
			continue
		}
		if parsed, end, matched := parseFullCandidate(base, index); matched {
			if parsed != nil && hasRightBoundary(base, end) {
				if !sameOrFirstCandidate(&candidate, *parsed) {
					return nil
				}
			}
			index = end
			continue
		}
		if parsed, end, matched := parseDayCandidate(base, index); matched {
			if parsed != nil && hasRightBoundary(base, end) {
				if !sameOrFirstCandidate(&candidate, *parsed) {
					return nil
				}
			}
			index = end
			continue
		}
		index++
	}
	return candidate
}

func sameOrFirstCandidate(existing **Candidate, next Candidate) bool {
	if *existing == nil {
		copy := next
		*existing = &copy
		return true
	}
	return (*existing).Precision == next.Precision && (*existing).CapturedLocal.Equal(next.CapturedLocal)
}

func parseFullCandidate(value string, start int) (*Candidate, int, bool) {
	if start+15 <= len(value) && asciiDigits(value[start:start+8]) &&
		(value[start+8] == 'T' || value[start+8] == '_' || value[start+8] == '-') && asciiDigits(value[start+9:start+15]) {
		return candidateFromParts(value[start:start+4], value[start+4:start+6], value[start+6:start+8],
			value[start+9:start+11], value[start+11:start+13], value[start+13:start+15], PrecisionSecond), start + 15, true
	}
	if start+19 <= len(value) && asciiDigits(value[start:start+4]) && value[start+4] == '-' &&
		asciiDigits(value[start+5:start+7]) && value[start+7] == '-' && asciiDigits(value[start+8:start+10]) &&
		(value[start+10] == 'T' || value[start+10] == ' ' || value[start+10] == '_' || value[start+10] == '-') &&
		asciiDigits(value[start+11:start+13]) && (value[start+13] == '-' || value[start+13] == '.') &&
		asciiDigits(value[start+14:start+16]) && (value[start+16] == '-' || value[start+16] == '.') && asciiDigits(value[start+17:start+19]) {
		return candidateFromParts(value[start:start+4], value[start+5:start+7], value[start+8:start+10],
			value[start+11:start+13], value[start+14:start+16], value[start+17:start+19], PrecisionSecond), start + 19, true
	}
	return nil, start, false
}

func parseDayCandidate(value string, start int) (*Candidate, int, bool) {
	if start+10 <= len(value) && asciiDigits(value[start:start+4]) && value[start+4] == '-' &&
		asciiDigits(value[start+5:start+7]) && value[start+7] == '-' && asciiDigits(value[start+8:start+10]) {
		return candidateFromParts(value[start:start+4], value[start+5:start+7], value[start+8:start+10], "", "", "", PrecisionDay), start + 10, true
	}
	if start+8 <= len(value) && asciiDigits(value[start:start+8]) {
		return candidateFromParts(value[start:start+4], value[start+4:start+6], value[start+6:start+8], "", "", "", PrecisionDay), start + 8, true
	}
	return nil, start, false
}

func candidateFromParts(year, month, day, hour, minute, second string, precision Precision) *Candidate {
	parse := func(value string) int {
		result := 0
		for index := 0; index < len(value); index++ {
			result = result*10 + int(value[index]-'0')
		}
		return result
	}
	yearValue, monthValue, dayValue := parse(year), parse(month), parse(day)
	if yearValue < 1900 || yearValue > 2100 || monthValue < 1 || monthValue > 12 || dayValue < 1 || dayValue > 31 {
		return nil
	}
	hourValue, minuteValue, secondValue := 0, 0, 0
	if precision == PrecisionSecond {
		hourValue, minuteValue, secondValue = parse(hour), parse(minute), parse(second)
		if hourValue > 23 || minuteValue > 59 || secondValue > 59 {
			return nil
		}
	}
	local := time.Date(yearValue, time.Month(monthValue), dayValue, hourValue, minuteValue, secondValue, 0, time.UTC)
	if local.Year() != yearValue || local.Month() != time.Month(monthValue) || local.Day() != dayValue {
		return nil
	}
	return &Candidate{CapturedLocal: local, Precision: precision}
}

func asciiDigits(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] < '0' || value[index] > '9' {
			return false
		}
	}
	return true
}

func hasLeftBoundary(value string, index int) bool {
	if index == 0 {
		return true
	}
	runeValue, _ := utf8.DecodeLastRuneInString(value[:index])
	return !unicode.IsLetter(runeValue) && !unicode.IsNumber(runeValue)
}

func hasRightBoundary(value string, index int) bool {
	if index == len(value) {
		return true
	}
	runeValue, _ := utf8.DecodeRuneInString(value[index:])
	return !unicode.IsLetter(runeValue) && !unicode.IsNumber(runeValue)
}

func hasControl(value string) bool {
	for _, runeValue := range value {
		if runeValue < 0x20 || runeValue == 0x7f || unicode.IsControl(runeValue) {
			return true
		}
	}
	return false
}

func basenameWithoutFinalExtension(value string) string {
	if index := strings.LastIndexAny(value, "/\\"); index >= 0 {
		value = value[index+1:]
	}
	if index := strings.LastIndexByte(value, '.'); index > 0 {
		value = value[:index]
	}
	return value
}
