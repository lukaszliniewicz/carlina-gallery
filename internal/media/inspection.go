package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photodetails"
)

var inspectionDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

const (
	// InspectionVersion identifies the normalized metadata contract, not merely
	// the installed libvips version.
	InspectionVersion = "libvips-v3"

	defaultInspectionMaximumBytes     int64 = 2 << 30
	defaultInspectionMaximumPixels    int64 = 250_000_000
	defaultInspectionMaximumDimension       = 65_535
	defaultInspectionMaximumBands           = 8
)

// InspectionOptions bounds untrusted decoding and names the supervised
// libvips and original RAW capture metadata commands used by the inspector.
type InspectionOptions struct {
	VIPSCommand               string
	VIPSHeaderCommand         string
	RawCaptureMetadataCommand string
	VIPSConcurrency           int
	MaximumBytes              int64
	MaximumPixels             int64
	MaximumDimension          int
	MaximumBands              int
	TemporaryRoot             string
}

// InspectionSource is one immutable object stream and the catalog facts it
// must match before any native decoder is invoked.
type InspectionSource struct {
	Reader io.Reader
	Bytes  int64
	SHA256 string
	Format imageformat.Format
	// Then, if it is set, gets the original of a photo that can be read. Its copy
	// on this machine is gone afterwards, so whatever else needs the original has
	// to be made now, or it is fetched again.
	Then func(Original)
}

// Inspection is what a photo turned out to be. Its text comes from the file and
// has been cleaned and shortened by photodetails.
type Inspection struct {
	Version      string
	SourceWidth  int
	SourceHeight int
	Width        int
	Height       int
	Orientation  int
	// CaptureDate is the one normalized DateTimeOriginal candidate extracted
	// by this inspector. It intentionally contains no raw metadata value.
	CaptureDate *CaptureDateCandidate
	// CapturedAt, CapturedLocal, and CapturedOffsetMinutes mirror CaptureDate
	// for the narrow existing worker contract. Catalog persistence treats
	// CaptureDate as authoritative and accepts these only when an older test
	// worker supplies no candidate at all.
	CapturedAt            *time.Time
	CapturedLocal         *time.Time
	CapturedOffsetMinutes *int16
	Warnings              []string
	Details               photodetails.Details
}

const (
	CaptureDateRuleEXIFOriginalV1 = "exif-original-v1"

	CaptureDateStatusResolved        = "resolved"
	CaptureDateStatusUnresolvedLocal = "unresolved_local"
	CaptureDateStatusRejected        = "rejected"

	CaptureDateRejectionDateTimeInvalid = "capture_datetime_invalid"
	CaptureDateRejectionOffsetInvalid   = "capture_offset_invalid"
)

// CaptureDateCandidate is a bounded, versioned outcome of one allowlisted
// EXIF DateTimeOriginal parse. A local timestamp is deliberately a wall time:
// it never carries a synthetic timezone. RejectionCode is bounded and never
// contains the source metadata value.
type CaptureDateCandidate struct {
	RuleVersion   string
	Status        string
	CapturedLocal *time.Time
	ResolvedAt    *time.Time
	OffsetMinutes *int16
	RejectionCode string
}

// InspectionError is safe to persist in a durable job. Message never includes
// a source path, filename, command output, or metadata value.
type InspectionError struct {
	Code      string
	Message   string
	Retryable bool
}

func (failure *InspectionError) Error() string { return failure.Message }

// ClassifyInspectionError converts an arbitrary error into bounded durable
// failure facts. Unknown errors are deliberately generic.
func ClassifyInspectionError(err error) (code, message string, retryable bool) {
	var failure *InspectionError
	if errors.As(err, &failure) {
		return failure.Code, failure.Message, failure.Retryable
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "media.timeout", "media inspection timed out", true
	}
	return "media.inspect_failed", "media inspection failed", true
}

// VIPSInspector copies an object into a private bounded temporary file,
// verifies its immutable facts, then invokes libvips through narrow commands.
type VIPSInspector struct {
	options InspectionOptions
	runner  commandRunner
}

// NewVIPSInspector validates resource limits and returns a production
// inspector backed by supervised os/exec commands.
func NewVIPSInspector(options InspectionOptions) (*VIPSInspector, error) {
	if options.VIPSConcurrency == 0 {
		options.VIPSConcurrency = defaultVIPSConcurrency
	}
	return newVIPSInspector(options, execCommandRunner{})
}

func newVIPSInspector(options InspectionOptions, runner commandRunner) (*VIPSInspector, error) {
	options.RawCaptureMetadataCommand = strings.TrimSpace(options.RawCaptureMetadataCommand)
	options.VIPSCommand = strings.TrimSpace(options.VIPSCommand)
	if options.VIPSCommand == "" {
		options.VIPSCommand = "vips"
	}
	options.VIPSHeaderCommand = strings.TrimSpace(options.VIPSHeaderCommand)
	if options.VIPSHeaderCommand == "" {
		options.VIPSHeaderCommand = "vipsheader"
	}
	if options.MaximumBytes == 0 {
		options.MaximumBytes = defaultInspectionMaximumBytes
	}
	if options.MaximumPixels == 0 {
		options.MaximumPixels = defaultInspectionMaximumPixels
	}
	if options.MaximumDimension == 0 {
		options.MaximumDimension = defaultInspectionMaximumDimension
	}
	if options.MaximumBands == 0 {
		options.MaximumBands = defaultInspectionMaximumBands
	}
	if options.MaximumBytes < 1 || options.MaximumBytes >= int64(^uint64(0)>>1) {
		return nil, fmt.Errorf("inspection byte limit must be positive")
	}
	if options.MaximumPixels < 1 || options.MaximumPixels > 2_000_000_000 {
		return nil, fmt.Errorf("inspection pixel limit must be between 1 and 2000000000")
	}
	if options.MaximumDimension < 1 || options.MaximumDimension > 1_000_000 {
		return nil, fmt.Errorf("inspection dimension limit must be between 1 and 1000000")
	}
	if options.MaximumBands < 1 || options.MaximumBands > 64 {
		return nil, fmt.Errorf("inspection band limit must be between 1 and 64")
	}
	if runner == nil {
		return nil, fmt.Errorf("inspection command runner is required")
	}
	if options.VIPSConcurrency > 0 {
		var err error
		runner, err = bindVIPSConcurrency(runner, options.VIPSCommand, options.VIPSConcurrency)
		if err != nil {
			return nil, err
		}
	}
	return &VIPSInspector{options: options, runner: runner}, nil
}

// Inspect verifies the source, rejects resource-shape violations before full
// decode, forces a complete strict decode, and extracts only allowlisted fields.
func (inspector *VIPSInspector) Inspect(ctx context.Context, source InspectionSource) (Inspection, error) {
	if source.Reader == nil || source.Bytes < 1 || source.Bytes > inspector.options.MaximumBytes ||
		!inspectionDigestPattern.MatchString(strings.ToLower(strings.TrimSpace(source.SHA256))) {
		return Inspection{}, inspectFailure("media.source_facts", "media source facts are invalid", false)
	}
	descriptor, supported := sourceDescriptor(source.Format)
	if !supported {
		return Inspection{}, inspectFailure("media.source_facts", "media source facts are invalid", false)
	}
	if err := ctx.Err(); err != nil {
		return Inspection{}, err
	}
	if descriptor.Raw && inspector.options.RawCaptureMetadataCommand == "" {
		return Inspection{}, inspectFailure("media.tool_unavailable", "media inspection tool is unavailable", true)
	}

	directory, err := os.MkdirTemp(inspector.options.TemporaryRoot, "carlina-inspect-")
	if err != nil {
		return Inspection{}, inspectFailure("media.temporary_storage", "media inspection temporary storage is unavailable", true)
	}
	defer os.RemoveAll(directory)
	if err := os.Chmod(directory, 0o700); err != nil {
		return Inspection{}, inspectFailure("media.temporary_storage", "media inspection temporary storage is unavailable", true)
	}
	inputPath := stagedSourcePath(directory, descriptor)
	inputSpec := sourceLoadSpec(inputPath, descriptor.Raw)
	if err := copyVerifiedSource(ctx, inputPath, source, inspector.options.MaximumBytes); err != nil {
		return Inspection{}, err
	}

	headerFields, blocks, err := inspector.inspectionHeaderFields(ctx, inputPath, descriptor.Raw)
	if err != nil {
		return Inspection{}, err
	}
	width, err := requiredPositiveInspectionHeader(headerFields, "width")
	if err != nil {
		return Inspection{}, err
	}
	height, err := requiredPositiveInspectionHeader(headerFields, "height")
	if err != nil {
		return Inspection{}, err
	}
	bands, err := requiredPositiveInspectionHeader(headerFields, "bands")
	if err != nil {
		return Inspection{}, err
	}
	if width > inspector.options.MaximumDimension || height > inspector.options.MaximumDimension ||
		int64(width) > inspector.options.MaximumPixels/int64(height) {
		return Inspection{}, inspectFailure("media.dimensions_exceeded", "media dimensions exceed the configured inspection limit", false)
	}
	if bands > inspector.options.MaximumBands {
		return Inspection{}, inspectFailure("media.bands_exceeded", "media bands exceed the configured inspection limit", false)
	}
	interpretation, found := headerFields["interpretation"]
	if !found || strings.TrimSpace(interpretation) == "" {
		return Inspection{}, inspectFailure("media.metadata_failed", "media header inspection failed", true)
	}
	if pages, found, err := positiveInspectionHeader(headerFields, "n-pages"); err != nil {
		return Inspection{}, err
	} else if found && pages > 1 {
		return Inspection{}, inspectFailure("media.multiframe_unsupported", "multi-frame media is not supported yet", false)
	}

	if err := inspector.forceDecode(ctx, inputSpec); err != nil {
		return Inspection{}, err
	}

	orientation := 1
	if value, found, err := positiveInspectionHeader(headerFields, "orientation"); err != nil {
		return Inspection{}, err
	} else if found && value <= 8 {
		orientation = value
	}

	values := make(metadataValues)
	for _, field := range allowlistedMetadataFields {
		if descriptor.Raw && (field == fieldDateTimeOriginal || field == fieldOffsetTimeOriginal || field == fieldSubSecTimeOriginal) {
			continue
		}
		value, found := headerFields[field]
		if found {
			values[field] = strings.TrimSpace(value)
		}
	}
	if descriptor.Raw {
		rawValues, err := inspector.rawCaptureMetadata(ctx, inputPath)
		if err != nil {
			return Inspection{}, err
		}
		for field, value := range rawValues {
			values[field] = value
		}
	}
	captureDate, captureWarnings := parseCaptureMetadata(values)
	details, err := readDetails(inputPath, source, descriptor.Raw, headerFields, blocks)
	if err != nil {
		return Inspection{}, err
	}
	displayWidth, displayHeight := width, height
	if orientation >= 5 {
		displayWidth, displayHeight = height, width
	}

	inspection := Inspection{
		Version:      InspectionVersion,
		SourceWidth:  width,
		SourceHeight: height,
		Width:        displayWidth,
		Height:       displayHeight,
		Orientation:  orientation,
		CaptureDate:  captureDate,
		Warnings:     normalizeInspectionWarnings(captureWarnings),
		Details:      details,
	}
	if captureDate != nil {
		inspection.CapturedAt = captureDate.ResolvedAt
		inspection.CapturedLocal = captureDate.CapturedLocal
		inspection.CapturedOffsetMinutes = captureDate.OffsetMinutes
	}
	if source.Then != nil {
		copied, err := os.Open(inputPath)
		if err != nil {
			return Inspection{}, inspectFailure("media.temporary_storage", "media inspection temporary storage is unavailable", true)
		}
		defer copied.Close()
		source.Then(Original{
			Reader: copied, Bytes: source.Bytes, SHA256: source.SHA256, Width: displayWidth, Height: displayHeight,
			Format: source.Format, verified: inputPath,
		})
	}
	return inspection, nil
}

// readDetails takes the metadata that libvips found. It finds none in files from
// cameras, and no EXIF in a TIFF.
func readDetails(path string, source InspectionSource, raw bool, fields metadataValues, blocks photodetails.Blocks) (photodetails.Details, error) {
	if !raw && source.Format != imageformat.FormatTIFF {
		return photodetails.Read(blocks), nil
	}
	file, err := os.Open(path)
	if err != nil {
		return photodetails.Details{}, inspectFailure("media.temporary_storage", "media inspection temporary storage is unavailable", true)
	}
	defer file.Close()
	details := photodetails.ReadFile(file, source.Bytes)
	if details.Lens == "" {
		// LibRaw knows the numbers that some cameras write instead of a name.
		details.Lens = photodetails.Name(fields[fieldRawLens])
	}
	return details, nil
}

func copyVerifiedSource(ctx context.Context, path string, source InspectionSource, maximumBytes int64) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return inspectFailure("media.temporary_storage", "media inspection temporary storage is unavailable", true)
	}
	remove := true
	defer func() {
		_ = file.Close()
		if remove {
			_ = os.Remove(path)
		}
	}()

	hash := sha256.New()
	reader := io.LimitReader(inspectionContextReader{ctx: ctx, source: source.Reader}, maximumBytes+1)
	written, copyErr := io.Copy(io.MultiWriter(file, hash), reader)
	if copyErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return inspectFailure("media.source_read", "media source could not be read", true)
	}
	if written > maximumBytes {
		return inspectFailure("media.source_too_large", "media source exceeds the configured byte limit", false)
	}
	if written != source.Bytes || hex.EncodeToString(hash.Sum(nil)) != strings.ToLower(source.SHA256) {
		return inspectFailure("media.source_integrity", "media source does not match its catalog checksum", false)
	}
	// This verified copy is disposable job scratch. Closing makes the writes
	// visible to native readers; crash recovery reacquires the authoritative
	// input rather than relying on this file surviving a power loss.
	if err := file.Close(); err != nil {
		return inspectFailure("media.temporary_storage", "media inspection temporary storage is unavailable", true)
	}
	remove = false
	return nil
}

func (inspector *VIPSInspector) forceDecode(ctx context.Context, path string) error {
	output, err := inspector.runner.Run(ctx, inspector.options.VIPSCommand,
		"avg", path)
	if err == nil {
		return nil
	}
	return classifyCommandFailure(ctx, err, output, "media.decode_failed", "media could not be decoded completely", false)
}

func classifyCommandFailure(ctx context.Context, err error, output []byte, code, message string, retryable bool) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	var executableError *exec.Error
	if errors.As(err, &executableError) {
		return inspectFailure("media.tool_unavailable", "media inspection tool is unavailable", true)
	}
	if outOfResources(err, output) {
		return inspectFailure(CodeToolResources, "an image tool ran out of memory or disk space", true)
	}
	return inspectFailure(code, message, retryable)
}

func inspectFailure(code, message string, retryable bool) error {
	return &InspectionError{Code: code, Message: message, Retryable: retryable}
}

func normalizeInspectionWarnings(values []string) []string {
	result := make([]string, 0, min(len(values), 32))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
		if len(result) == 32 {
			break
		}
	}
	return result
}

type inspectionContextReader struct {
	ctx    context.Context
	source io.Reader
}

func (reader inspectionContextReader) Read(buffer []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.source.Read(buffer)
}
