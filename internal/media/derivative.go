package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

const (
	DerivativeGeneratorContract = "libvips-v1"
	defaultDerivativeMaxBytes   = int64(512 << 20)
)

var derivativeIdentifierPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)

// DerivativeOptions names the supervised libvips commands and bounds every
// private source copy and encoded output.
type DerivativeOptions struct {
	VIPSCommand        string
	VIPSHeaderCommand  string
	VIPSConcurrency    int
	ICCProfile         string
	MaximumSourceBytes int64
	MaximumOutputBytes int64
	TemporaryRoot      string
}

// DerivativeSource carries immutable catalog facts for the already-inspected,
// display-oriented source. Reader still contains the original encoded bytes.
type DerivativeSource struct {
	Reader io.Reader
	Bytes  int64
	SHA256 string
	Width  int
	Height int
	Format imageformat.Format
}

// DerivativeRecipe is one immutable semantic size and fit definition.
type DerivativeRecipe struct {
	Key          string
	Width        int
	Height       int
	Fit          string
	AllowUpscale bool
}

// DerivativeFormat is an allowlisted typed encoder definition. No caller can
// pass raw libvips options through this contract.
type DerivativeFormat struct {
	Key         string
	MediaType   string
	Extension   string
	Quality     int
	Effort      *int
	Lossless    bool
	Progressive bool
}

// FocalPoint is normalized in display orientation. Center is (0.5, 0.5).
type FocalPoint struct {
	X float64
	Y float64
}

type DerivativeRequest struct {
	Source DerivativeSource
	Recipe DerivativeRecipe
	Format DerivativeFormat
	Focal  FocalPoint
}

// DerivativeBatchTarget is one ordered output in an immutable batch plan.
type DerivativeBatchTarget struct {
	Recipe DerivativeRecipe
	Format DerivativeFormat
	Focal  FocalPoint
}

// DerivativeBatch owns one private staged source and every temporary output
// created from it. Callers must close each returned Reader before requesting
// the next target and must close the batch on every return path.
type DerivativeBatch interface {
	Transform(context.Context, DerivativeBatchTarget) (DerivativeOutput, error)
	Close() error
}

// DerivativeOutput owns Reader. Closing it removes all private temporary
// files. ProfileSHA256 identifies the exact bounded sRGB profile supplied to
// the encoder, even when a codec reconstructs an equivalent embedded profile.
type DerivativeOutput struct {
	Reader         io.ReadCloser
	Width          int
	Height         int
	MediaType      string
	Extension      string
	Encoder        string
	EncoderVersion string
	ProfileSHA256  string
}

// DerivativeError is safe to persist in a durable job. It never contains a
// source path, user filename, command line, or native decoder output.
type DerivativeError struct {
	Code      string
	Message   string
	Retryable bool
}

func (failure *DerivativeError) Error() string { return failure.Message }

func ClassifyDerivativeError(err error) (code, message string, retryable bool) {
	var failure *DerivativeError
	if errors.As(err, &failure) {
		return failure.Code, failure.Message, failure.Retryable
	}
	var inspectionFailure *InspectionError
	if errors.As(err, &inspectionFailure) {
		return inspectionFailure.Code, inspectionFailure.Message, inspectionFailure.Retryable
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "media.derivative_timeout", "media derivative generation timed out", true
	}
	return "media.derivative_failed", "media derivative generation failed", true
}

// VIPSDerivativeTransformer implements a metadata-stripping, sRGB-tagged,
// no-upscale derivative contract for JPEG XL, AVIF, and JPEG.
type VIPSDerivativeTransformer struct {
	options        DerivativeOptions
	runner         commandRunner
	deepZoomRunner deepZoomCommandRunner
	profile        []byte
	profileDigest  string
}

func NewVIPSDerivativeTransformer(options DerivativeOptions) (*VIPSDerivativeTransformer, error) {
	if options.VIPSConcurrency == 0 {
		options.VIPSConcurrency = defaultVIPSConcurrency
	}
	return newVIPSDerivativeTransformer(options, execCommandRunner{})
}

func newVIPSDerivativeTransformer(options DerivativeOptions, runner commandRunner) (*VIPSDerivativeTransformer, error) {
	options.VIPSCommand = strings.TrimSpace(options.VIPSCommand)
	if options.VIPSCommand == "" {
		options.VIPSCommand = "vips"
	}
	options.VIPSHeaderCommand = strings.TrimSpace(options.VIPSHeaderCommand)
	if options.VIPSHeaderCommand == "" {
		options.VIPSHeaderCommand = "vipsheader"
	}
	if options.MaximumSourceBytes == 0 {
		options.MaximumSourceBytes = defaultInspectionMaximumBytes
	}
	if options.MaximumOutputBytes == 0 {
		options.MaximumOutputBytes = defaultDerivativeMaxBytes
	}
	if options.MaximumSourceBytes < 1 || options.MaximumSourceBytes >= int64(^uint64(0)>>1) {
		return nil, fmt.Errorf("derivative source byte limit must be positive")
	}
	if options.MaximumOutputBytes < 1 || options.MaximumOutputBytes > 2<<30 {
		return nil, fmt.Errorf("derivative output byte limit must be between 1 and 2147483648")
	}
	if runner == nil {
		return nil, fmt.Errorf("derivative command runner is required")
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
		return nil, fmt.Errorf("derivative sRGB profile is unavailable or invalid")
	}
	profile, err := readICCProfile(profilePath)
	if err != nil {
		return nil, fmt.Errorf("derivative sRGB profile is unavailable or invalid")
	}
	digest := sha256.Sum256(profile)
	var deepZoomRunner deepZoomCommandRunner = execDeepZoomCommandRunner{}
	if options.VIPSConcurrency > 0 {
		deepZoomRunner = vipsConcurrencyDeepZoomCommandRunner{
			runner: deepZoomRunner, vipsCommand: options.VIPSCommand, concurrency: options.VIPSConcurrency,
		}
	}
	return &VIPSDerivativeTransformer{
		options: options, runner: runner, deepZoomRunner: deepZoomRunner, profile: profile,
		profileDigest: hex.EncodeToString(digest[:]),
	}, nil
}

func (transformer *VIPSDerivativeTransformer) Transform(ctx context.Context, request DerivativeRequest) (DerivativeOutput, error) {
	if err := validateDerivativeRequest(request, transformer.options.MaximumSourceBytes); err != nil {
		return DerivativeOutput{}, err
	}
	target := DerivativeBatchTarget{Recipe: request.Recipe, Format: request.Format, Focal: request.Focal}
	batch, err := transformer.BeginBatch(ctx, request.Source, []DerivativeBatchTarget{target})
	if err != nil {
		return DerivativeOutput{}, err
	}
	output, err := batch.Transform(ctx, target)
	if err != nil {
		_ = batch.Close()
		return DerivativeOutput{}, err
	}
	nativeBatch, ok := batch.(*vipsDerivativeBatch)
	if !ok {
		_ = output.Reader.Close()
		_ = batch.Close()
		return DerivativeOutput{}, derivativeFailure("media.derivative_batch", "media derivative batch state is invalid", false)
	}
	output.Reader = &temporaryDerivativeReader{
		ReadCloser: output.Reader, batch: batch, directory: nativeBatch.directory,
	}
	return output, nil
}

// BeginBatch freezes and validates the complete plan before staging one verified
// source copy. Contain-only JPEG plans use the encoded source directly after a
// full validation decode; all other plans share one display-oriented native image.
func (transformer *VIPSDerivativeTransformer) BeginBatch(ctx context.Context, source DerivativeSource, targets []DerivativeBatchTarget) (DerivativeBatch, error) {
	if err := validateDerivativeSource(source, transformer.options.MaximumSourceBytes); err != nil {
		return nil, err
	}
	if len(targets) < 1 || len(targets) > 64 {
		return nil, derivativeFailure("media.derivative_batch", "media derivative batch state is invalid", false)
	}
	plan := make([]DerivativeBatchTarget, len(targets))
	direct := source.Format == imageformat.FormatJPEG
	for index, target := range targets {
		if target.Format.Effort != nil {
			effort := *target.Format.Effort
			target.Format.Effort = &effort
		}
		if err := validateDerivativeTarget(source, target); err != nil {
			return nil, err
		}
		plan[index] = target
		direct = direct && target.Recipe.Fit == "contain" && target.Format.Key == "jpeg"
	}
	descriptor, _ := sourceDescriptor(source.Format)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	temporaryRoot := transformer.options.TemporaryRoot
	if temporaryRoot == "" {
		temporaryRoot = os.TempDir()
	}
	temporaryRoot, err := filepath.Abs(temporaryRoot)
	if err != nil {
		return nil, derivativeFailure("media.temporary_storage", "media derivative temporary storage is unavailable", true)
	}
	directory, err := os.MkdirTemp(temporaryRoot, "carlina-derivative-")
	if err != nil {
		return nil, derivativeFailure("media.temporary_storage", "media derivative temporary storage is unavailable", true)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(directory)
		}
	}()
	if err := os.Chmod(directory, 0o700); err != nil {
		return nil, derivativeFailure("media.temporary_storage", "media derivative temporary storage is unavailable", true)
	}
	profilePath := filepath.Join(directory, "srgb.icc")
	if err := writePrivateFile(profilePath, transformer.profile); err != nil {
		return nil, derivativeFailure("media.temporary_storage", "media derivative temporary storage is unavailable", true)
	}
	inputPath := stagedSourcePath(directory, descriptor)
	inputSpec := sourceLoadSpec(inputPath, descriptor.Raw)
	if err := copyVerifiedSource(ctx, inputPath, InspectionSource{
		Reader: source.Reader, Bytes: source.Bytes, SHA256: source.SHA256, Format: source.Format,
	}, transformer.options.MaximumSourceBytes); err != nil {
		return nil, err
	}
	orientedPath := ""
	factsPath, factsMode, factsBytes := inputPath, "oriented-decode", transformer.options.MaximumSourceBytes
	if !direct {
		orientedPath = filepath.Join(directory, "oriented.v")
		if _, err := transformer.runner.Run(ctx, transformer.options.VIPSCommand, "autorot", inputSpec, orientedPath); err != nil {
			return nil, classifyDerivativeCommandFailure(ctx, err)
		}
		factsPath, factsMode, factsBytes = orientedPath, "header", int64(1<<40)
	}
	facts, err := transformer.imageFacts(ctx, factsMode, factsPath, factsBytes, source.Width, source.Height)
	if err != nil {
		return nil, err
	}
	if facts.Width != source.Width || facts.Height != source.Height {
		return nil, derivativeFailure("media.source_dimensions", "media source dimensions changed after inspection", false)
	}
	cleanup = false
	return &vipsDerivativeBatch{
		transformer: transformer, source: source, directory: directory,
		profilePath: profilePath, orientedPath: orientedPath, inputSpec: inputSpec, direct: direct,
		encoderVersion: facts.EncoderVersion, targets: plan,
		openReaders: make(map[*batchDerivativeReader]struct{}),
	}, nil
}

type vipsDerivativeBatch struct {
	transformer    *VIPSDerivativeTransformer
	source         DerivativeSource
	directory      string
	profilePath    string
	orientedPath   string
	inputSpec      string
	direct         bool
	encoderVersion string
	targets        []DerivativeBatchTarget

	operationMu sync.Mutex
	mu          sync.Mutex
	closed      bool
	removed     bool
	nextOutput  uint32
	openReaders map[*batchDerivativeReader]struct{}
}

func (batch *vipsDerivativeBatch) Transform(ctx context.Context, target DerivativeBatchTarget) (DerivativeOutput, error) {
	batch.operationMu.Lock()
	defer batch.operationMu.Unlock()
	if err := validateDerivativeTarget(batch.source, target); err != nil {
		return DerivativeOutput{}, err
	}
	batch.mu.Lock()
	if batch.closed || len(batch.openReaders) != 0 || int(batch.nextOutput) >= len(batch.targets) ||
		!sameDerivativeTarget(target, batch.targets[batch.nextOutput]) {
		batch.mu.Unlock()
		return DerivativeOutput{}, derivativeFailure("media.derivative_batch", "media derivative batch state is invalid", false)
	}
	target = batch.targets[batch.nextOutput]
	batch.nextOutput++
	outputNumber := batch.nextOutput
	batch.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return DerivativeOutput{}, err
	}

	outputPath := filepath.Join(batch.directory, fmt.Sprintf("derivative-%03d.%s", outputNumber, target.Format.Extension))
	outputSpec, err := derivativeOutputSpec(outputPath, batch.profilePath, target.Format)
	if err != nil {
		return DerivativeOutput{}, err
	}
	request := DerivativeRequest{Source: batch.source, Recipe: target.Recipe, Format: target.Format, Focal: target.Focal}
	fusedJPEG := !batch.direct && batch.source.Format == imageformat.FormatJPEG &&
		target.Recipe.Fit == "cover" && target.Format.Key == "jpeg"
	var width, height int
	if fusedJPEG {
		left, top, cropWidth, cropHeight := focalCrop(
			batch.source.Width, batch.source.Height,
			target.Recipe.Width, target.Recipe.Height,
			target.Focal.X, target.Focal.Y,
		)
		threads := batch.transformer.options.VIPSConcurrency
		if threads <= 0 {
			threads = 1
		}
		allowUpscale, progressive := "0", "0"
		if target.Recipe.AllowUpscale {
			allowUpscale = "1"
		}
		if target.Format.Progressive {
			progressive = "1"
		}
		factsJSON, renderErr := batch.transformer.runner.Run(ctx, batch.transformer.options.VIPSHeaderCommand,
			"--jpeg-crop-render-json-v1", strconv.Itoa(threads), strconv.FormatInt(int64(1<<40), 10),
			strconv.Itoa(batch.source.Width), strconv.Itoa(batch.source.Height), strconv.Itoa(left), strconv.Itoa(top),
			strconv.Itoa(cropWidth), strconv.Itoa(cropHeight), strconv.Itoa(target.Recipe.Width), strconv.Itoa(target.Recipe.Height),
			allowUpscale, strconv.Itoa(target.Format.Quality), progressive,
			strconv.FormatInt(batch.transformer.options.MaximumOutputBytes, 10),
			batch.orientedPath, outputPath, batch.profilePath)
		if renderErr != nil {
			return DerivativeOutput{}, classifyDerivativeCommandFailure(ctx, renderErr)
		}
		if err := ctx.Err(); err != nil {
			return DerivativeOutput{}, err
		}
		facts, factsErr := parseImageFacts(factsJSON)
		if factsErr != nil {
			return DerivativeOutput{}, factsErr
		}
		width, height, err = validateDerivativeFacts(facts, request, batch.encoderVersion)
	} else {
		thumbnailInput := batch.orientedPath
		if batch.direct {
			thumbnailInput = batch.inputSpec
		}
		croppedPath := ""
		if target.Recipe.Fit == "cover" {
			left, top, cropWidth, cropHeight := focalCrop(
				batch.source.Width, batch.source.Height,
				target.Recipe.Width, target.Recipe.Height,
				target.Focal.X, target.Focal.Y,
			)
			croppedPath = filepath.Join(batch.directory, fmt.Sprintf("cropped-%03d.v", outputNumber))
			if _, err := batch.transformer.runner.Run(ctx, batch.transformer.options.VIPSCommand, "crop", batch.orientedPath,
				croppedPath, strconv.Itoa(left), strconv.Itoa(top), strconv.Itoa(cropWidth), strconv.Itoa(cropHeight)); err != nil {
				return DerivativeOutput{}, classifyDerivativeCommandFailure(ctx, err)
			}
			thumbnailInput = croppedPath
		}
		arguments := []string{
			"thumbnail", thumbnailInput, outputSpec, strconv.Itoa(target.Recipe.Width),
			"--height", strconv.Itoa(target.Recipe.Height), "--size", "down",
		}
		if target.Recipe.AllowUpscale {
			arguments[len(arguments)-1] = "both"
		}
		arguments = append(arguments, "--output-profile", batch.profilePath)
		if batch.direct {
			arguments = append(arguments, "--fail-on", "error")
		}
		_, thumbnailErr := batch.transformer.runner.Run(ctx, batch.transformer.options.VIPSCommand, arguments...)
		if croppedPath != "" {
			if err := os.Remove(croppedPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return DerivativeOutput{}, derivativeFailure("media.temporary_storage", "media derivative temporary storage is unavailable", true)
			}
		}
		if thumbnailErr != nil {
			return DerivativeOutput{}, classifyDerivativeCommandFailure(ctx, thumbnailErr)
		}
		width, height, err = batch.transformer.verifyDerivative(ctx, outputPath, request, batch.encoderVersion)
	}
	if err != nil {
		return DerivativeOutput{}, err
	}
	info, err := os.Lstat(outputPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > batch.transformer.options.MaximumOutputBytes {
		return DerivativeOutput{}, derivativeFailure("media.derivative_output", "media derivative output is invalid", false)
	}
	file, err := os.Open(outputPath)
	if err != nil {
		return DerivativeOutput{}, derivativeFailure("media.temporary_storage", "media derivative temporary storage is unavailable", true)
	}
	reader := &batchDerivativeReader{File: file, batch: batch, path: outputPath}
	batch.mu.Lock()
	if batch.closed {
		batch.mu.Unlock()
		_ = file.Close()
		_ = os.Remove(outputPath)
		return DerivativeOutput{}, derivativeFailure("media.derivative_batch", "media derivative batch state is invalid", false)
	}
	batch.openReaders[reader] = struct{}{}
	batch.mu.Unlock()
	return DerivativeOutput{
		Reader: reader, Width: width, Height: height, MediaType: target.Format.MediaType,
		Extension: target.Format.Extension, Encoder: "libvips", EncoderVersion: batch.encoderVersion,
		ProfileSHA256: batch.transformer.profileDigest,
	}, nil
}

func (batch *vipsDerivativeBatch) Close() error {
	batch.operationMu.Lock()
	defer batch.operationMu.Unlock()
	batch.mu.Lock()
	readers := make([]*batchDerivativeReader, 0)
	if !batch.closed {
		batch.closed = true
		readers = make([]*batchDerivativeReader, 0, len(batch.openReaders))
		for reader := range batch.openReaders {
			readers = append(readers, reader)
		}
		batch.openReaders = nil
	}
	removed := batch.removed
	batch.mu.Unlock()
	var firstErr error
	for _, reader := range readers {
		if err := reader.closeFile(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if !removed {
		if err := os.RemoveAll(batch.directory); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			batch.mu.Lock()
			batch.removed = true
			batch.mu.Unlock()
		}
	}
	return firstErr
}

func validateDerivativeRequest(request DerivativeRequest, maximumSourceBytes int64) error {
	if err := validateDerivativeSource(request.Source, maximumSourceBytes); err != nil {
		return err
	}
	return validateDerivativeTarget(request.Source, DerivativeBatchTarget{
		Recipe: request.Recipe, Format: request.Format, Focal: request.Focal,
	})
}

func validateDerivativeSource(source DerivativeSource, maximumSourceBytes int64) error {
	if source.Reader == nil || source.Bytes < 1 || source.Bytes > maximumSourceBytes ||
		!inspectionDigestPattern.MatchString(strings.ToLower(strings.TrimSpace(source.SHA256))) ||
		source.Width < 1 || source.Height < 1 {
		return derivativeFailure("media.source_facts", "media derivative source facts are invalid", false)
	}
	if _, supported := sourceDescriptor(source.Format); !supported {
		return derivativeFailure("media.source_facts", "media derivative source facts are invalid", false)
	}
	return nil
}

func validateDerivativeTarget(source DerivativeSource, target DerivativeBatchTarget) error {
	if !derivativeIdentifierPattern.MatchString(target.Recipe.Key) ||
		target.Recipe.Width < 1 || target.Recipe.Width > 16384 ||
		target.Recipe.Height < 1 || target.Recipe.Height > 16384 ||
		(target.Recipe.Fit != "contain" && target.Recipe.Fit != "cover") {
		return derivativeFailure("media.derivative_recipe", "media derivative recipe is invalid", false)
	}
	if math.IsNaN(target.Focal.X) || math.IsInf(target.Focal.X, 0) || target.Focal.X < 0 || target.Focal.X > 1 ||
		math.IsNaN(target.Focal.Y) || math.IsInf(target.Focal.Y, 0) || target.Focal.Y < 0 || target.Focal.Y > 1 {
		return derivativeFailure("media.derivative_focal", "media derivative focal point is invalid", false)
	}
	if source.Width < 1 || source.Height < 1 {
		return derivativeFailure("media.source_facts", "media derivative source facts are invalid", false)
	}
	if _, err := derivativeOutputSpec("output", "profile", target.Format); err != nil {
		return err
	}
	return nil
}

func sameDerivativeTarget(left, right DerivativeBatchTarget) bool {
	if (left.Format.Effort == nil) != (right.Format.Effort == nil) {
		return false
	}
	if left.Format.Effort != nil && *left.Format.Effort != *right.Format.Effort {
		return false
	}
	left.Format.Effort, right.Format.Effort = nil, nil
	return left == right
}

func derivativeOutputSpec(outputPath, profilePath string, format DerivativeFormat) (string, error) {
	if !derivativeIdentifierPattern.MatchString(format.Key) || format.Quality < 1 || format.Quality > 100 ||
		format.Effort != nil && (*format.Effort < 0 || *format.Effort > 10) {
		return "", derivativeFailure("media.derivative_format", "media derivative format is invalid", false)
	}
	base := []string{"Q=" + strconv.Itoa(format.Quality), "keep=none", "profile=" + profilePath}
	if format.Effort != nil {
		base = append(base, "effort="+strconv.Itoa(*format.Effort))
	}
	switch format.Key {
	case "jxl":
		if format.MediaType != "image/jxl" || format.Extension != "jxl" || format.Progressive {
			return "", derivativeFailure("media.derivative_format", "media derivative format is invalid", false)
		}
		base = append(base, "lossless="+strconv.FormatBool(format.Lossless))
	case "avif":
		if format.MediaType != "image/avif" || format.Extension != "avif" || format.Progressive {
			return "", derivativeFailure("media.derivative_format", "media derivative format is invalid", false)
		}
		base = append(base, "compression=av1", "bitdepth=10", "lossless="+strconv.FormatBool(format.Lossless))
	case "jpeg":
		if format.MediaType != "image/jpeg" || format.Extension != "jpg" || format.Lossless || format.Effort != nil {
			return "", derivativeFailure("media.derivative_format", "media derivative format is invalid", false)
		}
		base = append(base, "optimize-coding=true", "interlace="+strconv.FormatBool(format.Progressive))
	default:
		return "", derivativeFailure("media.derivative_format", "media derivative format is unsupported", false)
	}
	return outputPath + "[" + strings.Join(base, ",") + "]", nil
}

func focalCrop(sourceWidth, sourceHeight, targetWidth, targetHeight int, focalX, focalY float64) (left, top, width, height int) {
	width, height = sourceWidth, sourceHeight
	if int64(sourceWidth)*int64(targetHeight) > int64(sourceHeight)*int64(targetWidth) {
		width = max(1, int(math.Round(float64(sourceHeight)*float64(targetWidth)/float64(targetHeight))))
	} else if int64(sourceWidth)*int64(targetHeight) < int64(sourceHeight)*int64(targetWidth) {
		height = max(1, int(math.Round(float64(sourceWidth)*float64(targetHeight)/float64(targetWidth))))
	}
	left = int(math.Round(focalX*float64(sourceWidth) - float64(width)/2))
	top = int(math.Round(focalY*float64(sourceHeight) - float64(height)/2))
	left = min(max(left, 0), sourceWidth-width)
	top = min(max(top, 0), sourceHeight-height)
	return left, top, width, height
}

func (transformer *VIPSDerivativeTransformer) verifyDerivative(ctx context.Context, path string, request DerivativeRequest, encoderVersion string) (int, int, error) {
	facts, err := transformer.imageFacts(ctx, "decode", path, transformer.options.MaximumOutputBytes,
		request.Recipe.Width, request.Recipe.Height)
	if err != nil {
		return 0, 0, err
	}
	return validateDerivativeFacts(facts, request, encoderVersion)
}

func validateDerivativeFacts(facts imageFacts, request DerivativeRequest, encoderVersion string) (int, int, error) {
	if facts.EncoderVersion != encoderVersion {
		return 0, 0, derivativeFailure("media.tool_invalid", "media derivative tool reported invalid image facts", true)
	}
	width, height := facts.Width, facts.Height
	if width > request.Recipe.Width || height > request.Recipe.Height ||
		(!request.Recipe.AllowUpscale && (width > request.Source.Width || height > request.Source.Height)) {
		return 0, 0, derivativeFailure("media.derivative_dimensions", "media derivative dimensions violate the recipe", false)
	}
	if !facts.ICCProfile {
		return 0, 0, derivativeFailure("media.derivative_profile", "media derivative is missing its color profile", false)
	}
	return width, height, nil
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

func classifyDerivativeCommandFailure(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	var executableError *exec.Error
	if errors.As(err, &executableError) {
		return derivativeFailure("media.tool_unavailable", "media derivative tool is unavailable", true)
	}
	return derivativeFailure("media.derivative_encode", "media derivative could not be encoded", true)
}

func derivativeFailure(code, message string, retryable bool) error {
	return &DerivativeError{Code: code, Message: message, Retryable: retryable}
}

type temporaryDerivativeReader struct {
	io.ReadCloser
	batch     DerivativeBatch
	directory string
	closed    bool
}

type batchDerivativeReader struct {
	*os.File
	batch  *vipsDerivativeBatch
	path   string
	mu     sync.Mutex
	closed bool
}

func (reader *batchDerivativeReader) Close() error {
	reader.mu.Lock()
	if reader.closed {
		reader.mu.Unlock()
		return nil
	}
	reader.closed = true
	closeErr := reader.closeAndRemoveLocked()
	reader.mu.Unlock()
	reader.batch.mu.Lock()
	if reader.batch.openReaders != nil {
		delete(reader.batch.openReaders, reader)
	}
	reader.batch.mu.Unlock()
	return closeErr
}

func (reader *batchDerivativeReader) closeFile() error {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	if reader.closed {
		return nil
	}
	reader.closed = true
	return reader.closeAndRemoveLocked()
}

func (reader *batchDerivativeReader) closeAndRemoveLocked() error {
	closeErr := reader.File.Close()
	removeErr := os.Remove(reader.path)
	if closeErr != nil {
		return closeErr
	}
	if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return removeErr
	}
	return nil
}

func (reader *temporaryDerivativeReader) Close() error {
	if reader.closed {
		return nil
	}
	reader.closed = true
	closeErr := reader.ReadCloser.Close()
	batchErr := reader.batch.Close()
	if closeErr != nil {
		return closeErr
	}
	return batchErr
}
