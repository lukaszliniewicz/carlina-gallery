// Package mediaruntime owns the installation-wide, immutable authority for
// native-media resource limits and release qualification. It deliberately does
// not start workers, run probes, or select a library derivative policy.
package mediaruntime

import (
	"errors"
	"fmt"
	"regexp"
	"time"
)

const (
	ProfileVersion     = 2
	ValidationContract = "media-doctor-release-v3"

	// MediaStackIdentity names the folder of the one native media stack that this
	// version supports. scripts/build-media-stack.sh builds it.
	MediaStackIdentity = "vips-8.18.5-jxl-0.12.0-libraw-0.22.2-tiff-deepzoom-raw-exif-v1-header-v1-render-v1"

	DefaultMaximumInspectionSourceBytes int64 = 2 << 30
	DefaultMaximumSourcePixels          int64 = 250_000_000
	DefaultMaximumSourceDimension             = 65_535
	DefaultMaximumDerivativeBytes       int64 = 512 << 20
	DefaultMaximumDecodeBytes           int64 = 4 << 30
	DefaultMaximumActiveMediaJobs             = 2
	DefaultMaximumNativeThreadsPerJob         = 1

	InspectionDecodeReservationBytes int64 = 1536 << 20
)

var (
	ErrInvalidInput = errors.New("media runtime input is invalid")
	ErrForbidden    = errors.New("media runtime authority is forbidden")
	ErrConflict     = errors.New("media runtime authority conflicts")
	ErrInactive     = errors.New("media runtime is inactive")
	ErrStale        = errors.New("media runtime authority is stale")
	ErrUnavailable  = errors.New("media runtime authority is unavailable")

	identityPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._:+-]{0,199}$`)
	uuidPattern     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	digestPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Actor is a current active system administrator. A blank SessionID denotes
// the narrowly supported trusted-CLI path; nonblank sessions are required to
// be current and bound to UserID inside every mutating transaction.
type Actor struct {
	UserID    string
	SessionID string
	RequestID string
}

// Limits are the complete typed resource contract for one profile. The source
// byte limit applies only while inspecting or transforming media; it is not a
// universal source-admission limit.
type Limits struct {
	MaximumInspectionSourceBytes int64 `json:"maximum_inspection_source_bytes"`
	MaximumSourcePixels          int64 `json:"maximum_source_pixels"`
	MaximumSourceDimension       int   `json:"maximum_source_dimension"`
	MaximumDerivativeBytes       int64 `json:"maximum_derivative_bytes"`
	MaximumDecodeBytes           int64 `json:"maximum_decode_bytes"`
	MaximumActiveMediaJobs       int   `json:"maximum_active_media_jobs"`
	MaximumNativeThreadsPerJob   int   `json:"maximum_native_threads_per_job"`
}

// ProfileInput stages exactly one current-version immutable profile.
type ProfileInput struct {
	MediaStackIdentity string
	Limits             Limits
}

// Profile is an internal, immutable profile identity. It is suitable for a
// trusted CLI and worker wiring, but not a browser DTO.
type Profile struct {
	ProfileID          string    `json:"-"`
	ProfileVersion     int       `json:"-"`
	ProfileDigest      string    `json:"-"`
	MediaStackIdentity string    `json:"-"`
	Limits             Limits    `json:"-"`
	CreatedAt          time.Time `json:"-"`
}

// CapabilityFacts is deliberately closed and contains only stable normalized
// release-qualification outcomes. It cannot retain doctor output, paths,
// commands, timings, sample names, or raw probe details.
type CapabilityFacts struct {
	ReleaseSuiteSuccess bool `json:"release_suite_success"`
	JPEGQualified       bool `json:"jpeg_qualified"`
	WebPQualified       bool `json:"webp_qualified"`
	AVIFQualified       bool `json:"avif_qualified"`
	JPEGXLQualified     bool `json:"jpeg_xl_qualified"`
	ICCQualified        bool `json:"icc_qualified"`
	RAWQualified        bool `json:"raw_qualified"`
}

// ValidationInput records an immutable release-suite observation for an exact
// staged profile. Status must be "ok" or "error". CapabilityDigest is derived
// locally from the public stable tuple and is never caller supplied.
type ValidationInput struct {
	ProfileID                  string
	ExpectedMediaStackIdentity string
	Status                     string
	ArtifactDigest             string `json:"-"`
	Facts                      CapabilityFacts
}

type Validation struct {
	ValidationID       int64           `json:"-"`
	ProfileID          string          `json:"-"`
	ProfileVersion     int             `json:"-"`
	ProfileDigest      string          `json:"-"`
	Status             string          `json:"-"`
	ValidationContract string          `json:"-"`
	MediaStackIdentity string          `json:"-"`
	ArtifactDigest     string          `json:"-"`
	CapabilityDigest   string          `json:"-"`
	Facts              CapabilityFacts `json:"-"`
	CreatedAt          time.Time       `json:"-"`
}

type ActivateInput struct {
	ExpectedGeneration int64
	ProfileID          string
	ValidationID       int64
	Reason             string
}

// Snapshot is the private exact active tuple. It is intentionally distinct
// from Status so identity/digest facts cannot accidentally reach the browser.
type Snapshot struct {
	ActivationGeneration int64           `json:"-"`
	Profile              Profile         `json:"-"`
	ValidationID         int64           `json:"-"`
	ValidationContract   string          `json:"-"`
	ArtifactDigest       string          `json:"-"`
	CapabilityDigest     string          `json:"-"`
	Facts                CapabilityFacts `json:"-"`
}

// Status is the safe installation projection. It omits profile IDs, all
// digests, stack identities, probe details, and worker/host facts.
type Status struct {
	State                string           `json:"state"`
	ActivationGeneration int64            `json:"activation_generation"`
	ValidationContract   string           `json:"validation_contract,omitempty"`
	Limits               *Limits          `json:"limits,omitempty"`
	Capabilities         *CapabilityFacts `json:"capabilities,omitempty"`
	RestartRequired      bool             `json:"restart_required"`
}

func (limits Limits) valid() bool {
	if limits.MaximumInspectionSourceBytes < 1 || limits.MaximumInspectionSourceBytes > 1<<40 ||
		limits.MaximumSourcePixels < 1 || limits.MaximumSourcePixels > 2_000_000_000 ||
		limits.MaximumSourceDimension < 1 || limits.MaximumSourceDimension > 1_000_000 ||
		limits.MaximumDerivativeBytes < 1 || limits.MaximumDerivativeBytes > 2<<30 ||
		limits.MaximumDecodeBytes < 512<<20 || limits.MaximumDecodeBytes > 5<<30 ||
		limits.MaximumActiveMediaJobs < 1 || limits.MaximumActiveMediaJobs > 8 ||
		limits.MaximumNativeThreadsPerJob < 1 || limits.MaximumNativeThreadsPerJob > 64 {
		return false
	}
	return limits.MaximumActiveMediaJobs < 2 ||
		limits.MaximumDecodeBytes >= InspectionDecodeReservationBytes+(512<<20)
}

func (profile ProfileInput) valid() bool {
	return identityPattern.MatchString(profile.MediaStackIdentity) && profile.Limits.valid()
}

func validUUID(value string) bool { return uuidPattern.MatchString(value) }

func validDigest(value string) bool { return digestPattern.MatchString(value) }

func (input ValidationInput) valid() bool {
	if !validUUID(input.ProfileID) || !identityPattern.MatchString(input.ExpectedMediaStackIdentity) ||
		!input.Facts.validFor(input.Status) {
		return false
	}
	if input.Status == "ok" {
		return validDigest(input.ArtifactDigest)
	}
	return input.ArtifactDigest == "" || validDigest(input.ArtifactDigest)
}

func (actor Actor) valid() bool {
	return validUUID(actor.UserID) && (actor.SessionID == "" || validUUID(actor.SessionID))
}

func (facts CapabilityFacts) validFor(status string) bool {
	if status != "ok" && status != "error" {
		return false
	}
	if status == "ok" {
		return facts.ReleaseSuiteSuccess && facts.JPEGQualified && facts.WebPQualified && facts.AVIFQualified &&
			facts.JPEGXLQualified && facts.ICCQualified && facts.RAWQualified
	}
	return true
}

func (snapshot Snapshot) String() string {
	return fmt.Sprintf("mediaruntime.Snapshot{ActivationGeneration:%d Profile:<redacted> ValidationID:%d ValidationContract:%q ArtifactDigest:<redacted> CapabilityDigest:<redacted>}", snapshot.ActivationGeneration, snapshot.ValidationID, snapshot.ValidationContract)
}

func (snapshot Snapshot) GoString() string { return snapshot.String() }
