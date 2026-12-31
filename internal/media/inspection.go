package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	// PicturesCommand and ICCProfile are those of the Renderer, for photos with
	// KeepPixels or Previews.
	PicturesCommand string
	ICCProfile      string
}

// InspectionSource is one immutable object stream and the catalog facts it
// must match before any native decoder is invoked.
type InspectionSource struct {
	Reader io.Reader
	Bytes  int64
	SHA256 string
	Format imageformat.Format
	// KeepPixels saves work if Then looks for faces: these and the previews are then
	// made from the pixels that were decoded for the check of the file.
	KeepPixels bool
	// Previews are those that Then makes. With them, a JPEG is read once for the check of
	// the file and for its previews.
	Previews []PreviewSize
	// Reserve, if it is set, waits for the memory that a photo of this size needs, also
	// for what Then does. Before that, the file is copied and its header is read.
	Reserve func(bytes int64) (release func(), err error)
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
	// CameraPicture says that all this is about the JPEG that the camera has put into a
	// RAW file, and not about the photo that would be developed.
	CameraPicture bool
	// CapturedLocal is what the clock of the camera showed. Its location means
	// nothing.
	CapturedLocal         *time.Time
	CapturedOffsetMinutes *int16
	Warnings              []string
	Details               photodetails.Details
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

const codeDiffers = "media.source_integrity"

// DiffersFromChecksum says that the file of a photo is not what it was when it came in.
func DiffersFromChecksum(err error) bool {
	var failure *InspectionError
	return errors.As(err, &failure) && failure.Code == codeDiffers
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
	if options.PicturesCommand != "" {
		profile, report := resolveICCProfile(options.ICCProfile)
		if report.Status != "ok" {
			return nil, fmt.Errorf("sRGB profile is unavailable or invalid")
		}
		options.ICCProfile = profile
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

	directory, err := privateFolder(inspector.options.TemporaryRoot, "inspect")
	if err != nil {
		return Inspection{}, inspectFailure("media.temporary_storage", "media inspection temporary storage is unavailable", true)
	}
	defer os.RemoveAll(directory)
	if err := os.Chmod(directory, 0o700); err != nil {
		return Inspection{}, inspectFailure("media.temporary_storage", "media inspection temporary storage is unavailable", true)
	}
	inputPath := stagedSourcePath(directory, descriptor)
	if err := copyVerifiedSource(ctx, inputPath, source, inspector.options.MaximumBytes); err != nil {
		return Inspection{}, err
	}

	headerFields, blocks, err := inspector.inspectionHeaderFields(ctx, inputPath, descriptor.Raw)
	if err != nil {
		return Inspection{}, err
	}
	size, err := inspector.measure(headerFields)
	if err != nil {
		return Inspection{}, err
	}
	photo := photoFile{inputPath, descriptor.Raw}
	var decoded *decodedOriginal
	var release func()
	if photo.raw {
		camera, cameraSize, err := inspector.fromCamera(ctx, photo)
		if err != nil {
			return Inspection{}, err
		}
		if camera.path != "" {
			decoded, release, err = inspector.decode(ctx, directory, source, camera, imageformat.FormatJPEG, cameraSize)
			var failure *InspectionError
			switch {
			case err == nil:
				photo, size = camera, cameraSize
			case !errors.As(err, &failure) || failure.Retryable:
				return Inspection{}, err
			}
			// Where only this JPEG is damaged, developing the photo still works.
		}
	}
	if release == nil {
		if decoded, release, err = inspector.decode(ctx, directory, source, photo, source.Format, size); err != nil {
			return Inspection{}, err
		}
	}
	defer release()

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
	clock, offset, captureWarnings := parseCaptureMetadata(values)
	details, err := readDetails(inputPath, source, descriptor.Raw, headerFields, blocks)
	if err != nil {
		return Inspection{}, err
	}
	displayWidth, displayHeight := size.width, size.height
	if size.orientation >= 5 {
		displayWidth, displayHeight = size.height, size.width
	}

	inspection := Inspection{
		Version:               InspectionVersion,
		SourceWidth:           size.width,
		SourceHeight:          size.height,
		Width:                 displayWidth,
		Height:                displayHeight,
		Orientation:           size.orientation,
		CameraPicture:         descriptor.Raw && !photo.raw,
		CapturedLocal:         clock,
		CapturedOffsetMinutes: offset,
		Warnings:              normalizeInspectionWarnings(captureWarnings),
		Details:               details,
	}
	if source.Then != nil {
		copied, err := os.Open(inputPath)
		if err != nil {
			return Inspection{}, inspectFailure("media.temporary_storage", "media inspection temporary storage is unavailable", true)
		}
		defer copied.Close()
		source.Then(Original{
			Reader: copied, Bytes: source.Bytes, SHA256: source.SHA256, Width: displayWidth, Height: displayHeight,
			Format: source.Format, CameraPicture: inspection.CameraPicture, verified: photo, decoded: decoded,
		})
	}
	return inspection, nil
}

// pictureSize is what has to be known of a picture before anything decodes it.
type pictureSize struct {
	// width and height are those in the file, before it is turned upright.
	width, height, orientation int
	// plain says that it has 8 bits for a colour and nothing transparent.
	plain bool
}

// measure reads the size of a picture and refuses what is too large.
func (inspector *VIPSInspector) measure(fields metadataValues) (pictureSize, error) {
	width, err := requiredPositiveInspectionHeader(fields, "width")
	if err != nil {
		return pictureSize{}, err
	}
	height, err := requiredPositiveInspectionHeader(fields, "height")
	if err != nil {
		return pictureSize{}, err
	}
	bands, err := requiredPositiveInspectionHeader(fields, "bands")
	if err != nil {
		return pictureSize{}, err
	}
	if width > inspector.options.MaximumDimension || height > inspector.options.MaximumDimension ||
		int64(width) > inspector.options.MaximumPixels/int64(height) {
		return pictureSize{}, inspectFailure("media.dimensions_exceeded", "media dimensions exceed the configured inspection limit", false)
	}
	if bands > inspector.options.MaximumBands {
		return pictureSize{}, inspectFailure("media.bands_exceeded", "media bands exceed the configured inspection limit", false)
	}
	interpretation, found := fields["interpretation"]
	if !found || strings.TrimSpace(interpretation) == "" {
		return pictureSize{}, inspectFailure("media.metadata_failed", "media header inspection failed", true)
	}
	if pages, found, err := positiveInspectionHeader(fields, "n-pages"); err != nil {
		return pictureSize{}, err
	} else if found && pages > 1 {
		return pictureSize{}, inspectFailure("media.multiframe_unsupported", "multi-frame media is not supported yet", false)
	}
	size := pictureSize{width: width, height: height, orientation: 1, plain: bands <= 3 && (interpretation == "srgb" || interpretation == "b-w")}
	if value, found, err := positiveInspectionHeader(fields, "orientation"); err != nil {
		return pictureSize{}, err
	} else if found && value <= 8 {
		size.orientation = value
	}
	return size, nil
}

// fromCamera returns the JPEG of the camera in a RAW file and its size, or a file without
// a path if there is none that can take the place of the developed photo.
func (inspector *VIPSInspector) fromCamera(ctx context.Context, photo photoFile) (photoFile, pictureSize, error) {
	path, _, output, err := cameraPicture(ctx, inspector.runner, inspector.options.RawCaptureMetadataCommand,
		inspector.options.MaximumBytes, photo.path)
	if err != nil {
		return photoFile{}, pictureSize{}, classifyCommandFailure(ctx, err, output, "media.metadata_failed", "media header inspection failed", true)
	}
	if path == "" {
		return photoFile{}, pictureSize{}, nil
	}
	fields, _, err := inspector.inspectionHeaderFields(ctx, path, false)
	if err == nil {
		var size pictureSize
		if size, err = inspector.measure(fields); err == nil {
			return photoFile{path: path}, size, nil
		}
	}
	if ctx.Err() != nil {
		return photoFile{}, pictureSize{}, ctx.Err()
	}
	if code, _, _ := ClassifyInspectionError(err); IsOutage(code) {
		return photoFile{}, pictureSize{}, err
	}
	return photoFile{}, pictureSize{}, nil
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
		return inspectFailure(codeDiffers, "media source does not match its catalog checksum", false)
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

// shrinkJPEG makes the picture for the previews, unless faces need all pixels. Even when
// it leaves most of the pixels out, the decoder of a JPEG reads the whole file, so it
// finds the same damage. Other decoders can take a smaller picture that lies in the file.
// Without a result, decode finds out whether the photo or only its colours are to blame.
func (inspector *VIPSInspector) shrinkJPEG(
	ctx context.Context, directory string, source InspectionSource, photo photoFile, format imageformat.Format, size pictureSize,
) *decodedOriginal {
	if format != imageformat.FormatJPEG || source.KeepPixels || len(source.Previews) == 0 || inspector.options.ICCProfile == "" {
		return nil
	}
	shrunk := &decodedOriginal{picture: filepath.Join(directory, "upright.v"), edge: longestEdge(source.Previews, size.width, size.height)}
	if _, err := inspector.runner.Run(ctx, inspector.options.VIPSCommand,
		uprightArguments(photo.spec(), shrunk.picture, inspector.options.ICCProfile, shrunk.edge)...); err != nil {
		return nil
	}
	return shrunk
}

// decode runs something that needs every pixel, so that a damaged photo is found. release
// gives back the memory for that and for everything that is made of the photo.
func (inspector *VIPSInspector) decode(
	ctx context.Context, directory string, source InspectionSource, photo photoFile, format imageformat.Format, size pictureSize,
) (decoded *decodedOriginal, release func(), err error) {
	release = func() {}
	if source.Reserve != nil {
		if release, err = source.Reserve(PhotoMemory(format, size.width, size.height, size.plain)); err != nil {
			return nil, nil, err
		}
	}
	if decoded = inspector.shrinkJPEG(ctx, directory, source, photo, format, size); decoded != nil {
		return decoded, release, nil
	}
	command, arguments := inspector.options.VIPSCommand, []string{"avg", photo.spec()}
	if source.KeepPixels {
		decoded = decodeInto(directory)
		command, arguments = inspector.options.PicturesCommand, decoded.arguments(inspector.options.ICCProfile, photo.spec())
	}
	if output, err := inspector.runner.Run(ctx, command, arguments...); err != nil {
		release()
		return nil, nil, classifyCommandFailure(ctx, err, output, "media.decode_failed", "media could not be decoded completely", false)
	}
	return decoded, release, nil
}

func classifyCommandFailure(ctx context.Context, err error, output []byte, code, message string, retryable bool) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if notStarted(err, output) {
		return withCause(inspectFailure("media.tool_unavailable", "media inspection tool is unavailable", true), err, output)
	}
	if diskFull.Match(output) {
		return withCause(inspectFailure("media.temporary_storage", "there is no disk space left for temporary files", true), err, output)
	}
	if outOfResources(err, output) {
		return withCause(inspectFailure(CodeToolResources, "an image tool ran out of memory", true), err, output)
	}
	return withCause(inspectFailure(code, message, retryable), err, output)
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
