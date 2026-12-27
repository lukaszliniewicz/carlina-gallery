// Package releasepack builds one local, unpacked signed Carlina release.
//
// It deliberately has no network, setup-application, or production trust-key
// dependency. A package is only an artifact suitable for the separately
// privileged setupapply.PublishSignedRelease primitive; it is not public setup
// or release activation.
package releasepack

import (
	"encoding/json"
	"errors"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

var (
	// Errors are deliberately value-free. In particular, package failures must
	// never reveal a private-key path, key bytes, tool output, or host paths.
	ErrInvalidInput = errors.New("invalid release package input")
	ErrSigningKey   = errors.New("invalid release signing key")
	ErrOutputExists = errors.New("release package output already exists")
	ErrVerification = errors.New("release package self-verification failed")
	ErrUnsupported  = errors.New("release packaging is supported only on Linux")
	ErrCommand      = errors.New("release build command failed")

	versionPattern  = regexp.MustCompile(`^v?[0-9]+\.[0-9]+(?:\.[0-9]+)?(?:-[0-9A-Za-z][0-9A-Za-z.-]{0,63})?(?:\+[0-9A-Za-z][0-9A-Za-z.-]{0,63})?$`)
	keyIDPattern    = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,127}$`)
	revisionPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// Spec is the explicit public release identity. Version accepts bounded
// project semver: v?MAJOR.MINOR[.PATCH][-PRERELEASE][+BUILD], at most 96
// bytes, with optional identifiers limited to ASCII alphanumeric, dot, and
// hyphen characters.
type Spec struct {
	Version   string
	Revision  string
	BuildTime time.Time
	SchemaMin uint32
	SchemaMax uint32
	KeyID     string
}

// Sources names already built local inputs. Linux packaging pins these paths
// beneath retained no-follow directory descriptors before it reads any bytes.
type Sources struct {
	Galleryd         string
	WebBuild         string
	ScriptsDir       string
	ThirdPartyNotice string
	KeyFile          string
}

// Request joins the pure packaging inputs. Output names a fresh final unpacked
// directory, never an archive.
type Request struct {
	Spec    Spec
	Sources Sources
	Output  string
}

// Result contains public release facts only.
type Result struct {
	Revision       string `json:"revision"`
	BundlePath     string `json:"bundle_path"`
	ManifestSHA256 string `json:"manifest_sha256"`
	FileCount      int    `json:"file_count"`
}

// LatestSchemaVersion obtains the candidate schema exclusively from the same
// validated embedded migration inventory compiled into galleryd.
func LatestSchemaVersion() (uint32, error) {
	migrations, err := database.LoadMigrations()
	if err != nil || len(migrations) == 0 {
		return 0, ErrInvalidInput
	}
	latest := migrations[len(migrations)-1].Version
	if latest < 1 || latest > int64(^uint32(0)) {
		return 0, ErrInvalidInput
	}
	return uint32(latest), nil
}

// ValidateSpec validates explicit release identity and schema compatibility.
func ValidateSpec(spec Spec, latestSchema uint32) error {
	if len(spec.Version) > 96 || !versionPattern.MatchString(spec.Version) ||
		!revisionPattern.MatchString(spec.Revision) || !keyIDPattern.MatchString(spec.KeyID) ||
		spec.BuildTime.IsZero() || spec.BuildTime.Location() != time.UTC ||
		spec.BuildTime.Nanosecond() != 0 || spec.SchemaMin == 0 || spec.SchemaMin > spec.SchemaMax ||
		latestSchema == 0 || latestSchema < spec.SchemaMin || latestSchema > spec.SchemaMax {
		return ErrInvalidInput
	}
	return nil
}

// BuildTimeString is the sole build-time representation permitted in ldflags.
func BuildTimeString(value time.Time) (string, error) {
	if value.IsZero() || value.Location() != time.UTC || value.Nanosecond() != 0 {
		return "", ErrInvalidInput
	}
	return value.Format(time.RFC3339), nil
}

// FormatResult writes the closed public result format used by the command.
func FormatResult(result Result) string {
	encoded, err := json.Marshal(result)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

func validPathText(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	for _, character := range value {
		if character < 0x20 || character == 0x7f {
			return false
		}
	}
	return true
}

// IsOutputConflict reports the safe no-replace terminal condition.
func IsOutputConflict(err error) bool {
	return errors.Is(err, ErrOutputExists)
}
