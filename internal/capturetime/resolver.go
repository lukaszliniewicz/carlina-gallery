package capturetime

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxTZifBytes       = 1 << 20
	maxTZifTransitions = 200_000
	maxTZifTypes       = 256
	minimumWallYear    = 1900
	maximumWallYear    = 2200
	systemZoneinfoRoot = "/usr/share/zoneinfo"
)

var (
	// ErrInvalidZone deliberately does not include browser-supplied zone text.
	ErrInvalidZone = errors.New("capture timezone is invalid")
	// ErrInvalidWallTime deliberately does not include EXIF wall-time text.
	ErrInvalidWallTime = errors.New("capture wall time is invalid")
	// ErrTZDataUnavailable means the fixed resolver authority is unavailable or
	// malformed. Callers must fail closed rather than falling back to host time.
	ErrTZDataUnavailable = errors.New("capture timezone data is unavailable")
	// ErrTZDataDrift fences a worker from mixing a policy revision with newer
	// (or older) timezone rules.
	ErrTZDataDrift = errors.New("capture timezone data version changed")
)

// ResolutionStatus is the closed result of interpreting one local camera timestamp.
type ResolutionStatus string

const (
	StatusResolved    ResolutionStatus = "resolved"
	StatusAmbiguous   ResolutionStatus = "ambiguous"
	StatusNonexistent ResolutionStatus = "nonexistent"
)

// Resolution contains an instant only when a wall time has exactly one valid
// UTC candidate under the immutable TZif bytes selected by the policy.
type Resolution struct {
	Status        ResolutionStatus
	Instant       time.Time
	OffsetSeconds int
	OffsetMinutes int
}

// Resolver is intentionally small so deterministic in-memory TZif fixtures
// can exercise workers on every supported Go platform.
type Resolver interface {
	TZDataVersion() string
	CanonicalZones() []string
	CanonicalZone(string) (string, error)
	Resolve(string, time.Time) (Resolution, error)
}

// RequireTZDataVersion is the worker fence for a persisted policy revision.
func RequireTZDataVersion(resolver Resolver, expected string) error {
	if resolver == nil || expected == "" || resolver.TZDataVersion() != expected {
		return ErrTZDataDrift
	}
	return nil
}

// PureResolver is a deterministic resolver backed by explicitly supplied
// TZif bytes. It has no dependency on the machine's local timezone.
type PureResolver struct {
	version string
	zones   map[string]zone
}

type zone struct {
	location *time.Location
	offsets  []int
}

// NewPureResolver validates a finite, canonical zone set and remembers exact
// TZif bytes through Go's LoadLocationFromTZData. The caller owns discovery of
// the authoritative files; aliases are rejected simply by omitting them.
func NewPureResolver(version string, data map[string][]byte) (*PureResolver, error) {
	version = strings.TrimSpace(version)
	if !validTZDataVersion(version) || len(data) == 0 || len(data) > 1024 {
		return nil, ErrTZDataUnavailable
	}
	resolver := &PureResolver{version: version, zones: make(map[string]zone, len(data))}
	for name, bytes := range data {
		if !validCanonicalZoneName(name) || len(bytes) == 0 || len(bytes) > maxTZifBytes {
			return nil, ErrTZDataUnavailable
		}
		offsets, err := parseTZifOffsets(bytes)
		if err != nil {
			return nil, ErrTZDataUnavailable
		}
		location, err := time.LoadLocationFromTZData(name, bytes)
		if err != nil {
			return nil, ErrTZDataUnavailable
		}
		resolver.zones[name] = zone{location: location, offsets: offsets}
	}
	if _, ok := resolver.zones["UTC"]; !ok {
		return nil, ErrTZDataUnavailable
	}
	return resolver, nil
}

// TZDataVersion is the exact version that supplied this resolver's bytes.
func (resolver *PureResolver) TZDataVersion() string {
	if resolver == nil {
		return ""
	}
	return resolver.version
}

// CanonicalZones returns a sorted defensive copy of the exact, finite zone set
// backed by this resolver. It intentionally exposes neither TZif bytes nor the
// system path that supplied them.
func (resolver *PureResolver) CanonicalZones() []string {
	if resolver == nil {
		return nil
	}
	zones := make([]string, 0, len(resolver.zones))
	for name := range resolver.zones {
		zones = append(zones, name)
	}
	sort.Strings(zones)
	return zones
}

// CanonicalZone accepts only a member of this resolver's fixed canonical
// zone set. In particular, a valid IANA alias is not silently rewritten.
func (resolver *PureResolver) CanonicalZone(rawZone string) (string, error) {
	if resolver == nil {
		return "", ErrTZDataUnavailable
	}
	zoneName, err := canonicalZone(rawZone)
	if err != nil {
		return "", err
	}
	if _, ok := resolver.zones[zoneName]; !ok {
		return "", ErrInvalidZone
	}
	return zoneName, nil
}

// Resolve returns every valid UTC candidate implied by TZif-supported offsets.
// It never trusts time.Date's single-choice DST behavior: each candidate is
// round-tripped through the loaded TZif location and compared component-wise.
func (resolver *PureResolver) Resolve(rawZone string, local time.Time) (Resolution, error) {
	if resolver == nil {
		return Resolution{}, ErrTZDataUnavailable
	}
	zoneName, err := resolver.CanonicalZone(rawZone)
	if err != nil {
		return Resolution{}, err
	}
	zone := resolver.zones[zoneName]
	if local.IsZero() || local.Year() < minimumWallYear || local.Year() > maximumWallYear {
		return Resolution{}, ErrInvalidWallTime
	}

	// The UTC construction is only a stable integer representation of the wall
	// clock fields. It is never treated as the timezone conversion itself.
	wall := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), local.Second(), local.Nanosecond(), time.UTC)
	candidates := make([]candidate, 0, 2)
	for _, offset := range zone.offsets {
		instant := wall.Add(-time.Duration(offset) * time.Second)
		inZone := instant.In(zone.location)
		if inZone.Year() != local.Year() || inZone.Month() != local.Month() || inZone.Day() != local.Day() ||
			inZone.Hour() != local.Hour() || inZone.Minute() != local.Minute() || inZone.Second() != local.Second() ||
			inZone.Nanosecond() != local.Nanosecond() {
			continue
		}
		_, actualOffset := inZone.Zone()
		if actualOffset != offset {
			continue
		}
		candidates = append(candidates, candidate{instant: instant.UTC(), offset: offset})
	}
	if len(candidates) == 0 {
		return Resolution{Status: StatusNonexistent}, nil
	}
	if len(candidates) != 1 {
		return Resolution{Status: StatusAmbiguous}, nil
	}
	return Resolution{
		Status:        StatusResolved,
		Instant:       candidates[0].instant,
		OffsetSeconds: candidates[0].offset,
		OffsetMinutes: candidates[0].offset / 60,
	}, nil
}

type candidate struct {
	instant time.Time
	offset  int
}

func canonicalZone(value string) (string, error) {
	if value != strings.TrimSpace(value) || !validCanonicalZoneName(value) {
		return "", ErrInvalidZone
	}
	return value, nil
}

func validCanonicalZoneName(value string) bool {
	if !utf8.ValidString(value) || len(value) == 0 || len(value) > 128 || value == "." || value == ".." {
		return false
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." || len(segment) > 64 {
			return false
		}
		for _, character := range segment {
			if !(character >= 'A' && character <= 'Z') && !(character >= 'a' && character <= 'z') &&
				!(character >= '0' && character <= '9') && character != '_' && character != '-' && character != '+' && character != '.' {
				return false
			}
		}
	}
	return true
}

func validTZDataVersion(value string) bool {
	if len(value) < 2 || len(value) > 32 || !utf8.ValidString(value) {
		return false
	}
	for _, character := range value {
		if !(character >= '0' && character <= '9') && !(character >= 'a' && character <= 'z') && character != '.' && character != '-' {
			return false
		}
	}
	return true
}

// parseTZifOffsets validates only the bounded structural elements we need: it
// selects the 64-bit block when present and returns the finite set of UTC
// offsets available to the location. Go parses the same bytes for transition
// rules; candidate round-trips above remain the final authority.
func parseTZifOffsets(data []byte) ([]int, error) {
	if len(data) < 44 || len(data) > maxTZifBytes || string(data[:4]) != "TZif" {
		return nil, errors.New("invalid tzif")
	}
	first, err := parseTZifBlock(data, 0, 4)
	if err != nil {
		return nil, err
	}
	block := first
	if data[4] >= '2' && data[4] <= '4' {
		if first.end+44 > len(data) || string(data[first.end:first.end+4]) != "TZif" {
			return nil, errors.New("missing second tzif header")
		}
		block, err = parseTZifBlock(data, first.end, 8)
		if err != nil {
			return nil, err
		}
	}
	if len(block.offsets) == 0 {
		return nil, errors.New("tzif has no offsets")
	}
	sort.Ints(block.offsets)
	unique := block.offsets[:0]
	for _, offset := range block.offsets {
		if len(unique) == 0 || unique[len(unique)-1] != offset {
			unique = append(unique, offset)
		}
	}
	return unique, nil
}

type tzifBlock struct {
	offsets []int
	end     int
}

func parseTZifBlock(data []byte, start, timeSize int) (tzifBlock, error) {
	if start < 0 || start+44 > len(data) || (timeSize != 4 && timeSize != 8) {
		return tzifBlock{}, errors.New("invalid tzif header")
	}
	counts := [6]uint32{}
	for index := range counts {
		counts[index] = binary.BigEndian.Uint32(data[start+20+index*4 : start+24+index*4])
	}
	standardCount, utcCount, leapCount, transitionCount, typeCount, abbreviationCount :=
		counts[0], counts[1], counts[2], counts[3], counts[4], counts[5]
	if transitionCount > maxTZifTransitions || typeCount == 0 || typeCount > maxTZifTypes || abbreviationCount > 8192 ||
		standardCount > typeCount || utcCount > typeCount || leapCount > maxTZifTransitions {
		return tzifBlock{}, errors.New("tzif counts exceed bounds")
	}
	end64 := int64(start + 44)
	end64 += int64(transitionCount) * int64(timeSize)
	end64 += int64(transitionCount)
	typesAt := end64
	end64 += int64(typeCount) * 6
	end64 += int64(abbreviationCount)
	end64 += int64(leapCount) * int64(timeSize+4)
	end64 += int64(standardCount + utcCount)
	if end64 > int64(len(data)) || typesAt > int64(len(data)) {
		return tzifBlock{}, errors.New("truncated tzif")
	}
	offsets := make([]int, 0, typeCount)
	for index := uint32(0); index < typeCount; index++ {
		at := int(typesAt) + int(index)*6
		offset := int(int32(binary.BigEndian.Uint32(data[at : at+4])))
		// TZif may include historic seconds-level LMT offsets. Keep the exact
		// value for candidate validation, while the persistence layer can reject
		// an unsupported legacy derived representation deliberately.
		if offset < -18*60*60 || offset > 18*60*60 {
			return tzifBlock{}, fmt.Errorf("tzif offset outside policy bounds")
		}
		offsets = append(offsets, offset)
	}
	return tzifBlock{offsets: offsets, end: int(end64)}, nil
}
