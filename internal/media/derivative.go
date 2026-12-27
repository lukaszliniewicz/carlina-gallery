package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

// DerivativeOptions names the supervised libvips command and bounds every private
// source copy and every tile of a deep zoom.
type DerivativeOptions struct {
	VIPSCommand        string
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

// VIPSDerivativeTransformer makes the previews and the deep zoom of a photo: JPEGs
// in sRGB, without metadata, and never larger than the photo.
type VIPSDerivativeTransformer struct {
	options        DerivativeOptions
	runner         commandRunner
	deepZoomRunner deepZoomCommandRunner
	profile        []byte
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
	if options.MaximumSourceBytes == 0 {
		options.MaximumSourceBytes = defaultInspectionMaximumBytes
	}
	if options.MaximumOutputBytes == 0 {
		options.MaximumOutputBytes = 512 << 20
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
	var deepZoomRunner deepZoomCommandRunner = execDeepZoomCommandRunner{}
	if options.VIPSConcurrency > 0 {
		deepZoomRunner = vipsConcurrencyDeepZoomCommandRunner{
			runner: deepZoomRunner, vipsCommand: options.VIPSCommand, concurrency: options.VIPSConcurrency,
		}
	}
	return &VIPSDerivativeTransformer{
		options: options, runner: runner, deepZoomRunner: deepZoomRunner, profile: profile,
	}, nil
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
