package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

// RendererOptions names the supervised libvips command and bounds every private
// source copy and every tile of a deep zoom.
type RendererOptions struct {
	VIPSCommand        string
	VIPSConcurrency    int
	ICCProfile         string
	MaximumSourceBytes int64
	MaximumOutputBytes int64
	TemporaryRoot      string
	// PicturesCommand is scripts/pictures.c, and FacesCommand scripts/faces.c. The
	// models are files: FaceModel finds faces, and SFaceModel or BuffaloLModel tells them
	// apart. The last one is there only if somebody has chosen it.
	PicturesCommand string
	FacesCommand    string
	FaceModel       string
	SFaceModel      string
	BuffaloLModel   string
	// CameraPictureCommand is CameraPictureProgram if it is empty.
	CameraPictureCommand string
}

// Original is the file of a photo that has been inspected. Width and Height are
// those of the upright photo; Reader has the bytes as they are.
type Original struct {
	Reader io.Reader
	Bytes  int64
	SHA256 string
	Width  int
	Height int
	Format imageformat.Format
	// CameraPicture says that the photo was inspected with the JPEG that the camera has
	// put into the RAW file. Everything made of it comes from there as well.
	CameraPicture bool
	// verified is the file to read, if this package has copied and checked the one in
	// Reader already. It then needs no further copy.
	verified photoFile
	// decoded has the pixels of the file in Reader, if they were kept.
	decoded *decodedOriginal
}

// RenderError is safe to persist in a durable job. It never contains a
// source path, user filename, command line, or native decoder output.
type RenderError struct {
	Code      string
	Message   string
	Retryable bool
}

func (failure *RenderError) Error() string { return failure.Message }

func ClassifyRenderError(err error) (code, message string, retryable bool) {
	var failure *RenderError
	if errors.As(err, &failure) {
		return failure.Code, failure.Message, failure.Retryable
	}
	var inspectionFailure *InspectionError
	if errors.As(err, &inspectionFailure) {
		return inspectionFailure.Code, inspectionFailure.Message, inspectionFailure.Retryable
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "media.preview_timeout", "preview generation timed out", true
	}
	return "media.preview_failed", "preview generation failed", true
}

// Renderer makes the previews and the deep zoom of a photo: pictures in sRGB, without
// other metadata, and never larger than the photo.
type Renderer struct {
	options        RendererOptions
	runner         commandRunner
	deepZoomRunner deepZoomCommandRunner
	profile        []byte
	detector       faceDetector
	markedDetector faceDetector
	describers     map[string]faceDescriber
}

func NewRenderer(options RendererOptions) (*Renderer, error) {
	if options.VIPSConcurrency == 0 {
		options.VIPSConcurrency = defaultVIPSConcurrency
	}
	return newRenderer(options, execCommandRunner{})
}

func newRenderer(options RendererOptions, runner commandRunner) (*Renderer, error) {
	options.VIPSCommand = strings.TrimSpace(options.VIPSCommand)
	if options.VIPSCommand == "" {
		options.VIPSCommand = "vips"
	}
	if options.CameraPictureCommand == "" {
		options.CameraPictureCommand = CameraPictureProgram
	}
	if options.MaximumSourceBytes == 0 {
		options.MaximumSourceBytes = defaultInspectionMaximumBytes
	}
	if options.MaximumOutputBytes == 0 {
		options.MaximumOutputBytes = 512 << 20
	}
	if options.MaximumSourceBytes < 1 || options.MaximumSourceBytes >= int64(^uint64(0)>>1) {
		return nil, fmt.Errorf("source byte limit must be positive")
	}
	if options.MaximumOutputBytes < 1 || options.MaximumOutputBytes > 2<<30 {
		return nil, fmt.Errorf("output byte limit must be between 1 and 2147483648")
	}
	if runner == nil {
		return nil, fmt.Errorf("render command runner is required")
	}
	if options.VIPSConcurrency > 0 {
		var err error
		runner, err = bindVIPSConcurrency(runner, options.VIPSCommand, options.VIPSConcurrency)
		if err != nil {
			return nil, err
		}
	}
	profilePath, report := resolveICCProfile(options.ICCProfile)
	if report.Status != "ok" {
		return nil, fmt.Errorf("sRGB profile is unavailable or invalid")
	}
	profile, err := readICCProfile(profilePath)
	if err != nil {
		return nil, fmt.Errorf("sRGB profile is unavailable or invalid")
	}
	var deepZoomRunner deepZoomCommandRunner = execDeepZoomCommandRunner{}
	if options.VIPSConcurrency > 0 {
		deepZoomRunner = vipsConcurrencyDeepZoomCommandRunner{
			runner: deepZoomRunner, vipsCommand: options.VIPSCommand, concurrency: options.VIPSConcurrency,
		}
	}
	return &Renderer{
		options: options, runner: runner, deepZoomRunner: deepZoomRunner, profile: profile,
		detector:       newFaceProgram(options.FacesCommand, "find", options.FaceModel, strconv.FormatFloat(minimumFaceScore, 'f', -1, 64)),
		markedDetector: newFaceProgram(options.FacesCommand, "find", options.FaceModel, strconv.FormatFloat(markedFaceScore, 'f', -1, 64)),
		describers: map[string]faceDescriber{
			SFace:    newFaceProgram(options.FacesCommand, "describe", "sface", options.SFaceModel),
			BuffaloL: newFaceProgram(options.FacesCommand, "describe", "arcface", options.BuffaloLModel),
		},
	}, nil
}

func validateOriginal(source Original, maximumSourceBytes int64) error {
	if source.Reader == nil || source.Bytes < 1 || source.Bytes > maximumSourceBytes ||
		!inspectionDigestPattern.MatchString(strings.ToLower(strings.TrimSpace(source.SHA256))) ||
		source.Width < 1 || source.Height < 1 {
		return renderFailure("media.source_facts", "the facts of the original are invalid", false)
	}
	if _, supported := sourceDescriptor(source.Format); !supported {
		return renderFailure("media.source_facts", "the facts of the original are invalid", false)
	}
	return nil
}

func normalizeEncoderVersion(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 200 {
		return "", fmt.Errorf("invalid encoder version")
	}
	for _, character := range value {
		if character < 0x20 || character == 0x7f {
			return "", fmt.Errorf("invalid encoder version")
		}
	}
	return value, nil
}

func writePrivateFile(path string, contents []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(contents)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func classifyRenderCommandFailure(ctx context.Context, err error, output []byte) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if notStarted(err, output) {
		return withCause(renderFailure("media.tool_unavailable", "preview tool is unavailable", true), err, output)
	}
	if diskFull.Match(output) {
		return withCause(renderFailure("media.temporary_storage", "there is no disk space left for temporary files", true), err, output)
	}
	if outOfResources(err, output) {
		return withCause(renderFailure(CodeToolResources, "an image tool ran out of memory", true), err, output)
	}
	return withCause(renderFailure("media.preview_encode", "preview could not be encoded", true), err, output)
}

func renderFailure(code, message string, retryable bool) error {
	return &RenderError{Code: code, Message: message, Retryable: retryable}
}
