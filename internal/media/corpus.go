package media

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/iccprofile"
)

const (
	releaseCorpusVersion = "release-v1"
	largeFixtureWidth    = 4000
	largeFixtureHeight   = 3000
	maxICCProfileBytes   = iccprofile.MaxProfileBytes
)

func probeReleaseCorpus(
	ctx context.Context,
	runner commandRunner,
	command string,
	probeDirectory string,
	inputPath string,
	profilePath string,
	profile ColorProfileProbe,
) []CorpusProbe {
	checks := make([]CorpusProbe, 0, 3+len(codecProbes)*4)
	checks = append(checks, probeOrientation(ctx, runner, command, probeDirectory))
	checks = append(checks, probeAlpha(ctx, runner, command, probeDirectory)...)
	checks = append(checks, probeICC(ctx, runner, command, probeDirectory, inputPath, profilePath, profile)...)
	checks = append(checks, probeCorruptInputs(ctx, runner, command, probeDirectory)...)
	checks = append(checks, probeLargeInput(ctx, runner, command, probeDirectory)...)
	return checks
}

func resolveICCProfile(configured string) (string, ColorProfileProbe) {
	configured = strings.TrimSpace(configured)
	if configured != "" {
		profile, err := readICCProfile(configured)
		if err != nil {
			return "", ColorProfileProbe{
				Status: "error", Source: "configured", Message: "configured ICC profile is unavailable or invalid",
			}
		}
		return configured, describeICCProfile("configured", profile)
	}

	for _, candidate := range iccprofile.SystemCandidates() {
		profile, err := readICCProfile(candidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", ColorProfileProbe{
				Status: "error", Source: "system", Message: "system ICC profile is invalid",
			}
		}
		return candidate, describeICCProfile("system", profile)
	}
	return "", ColorProfileProbe{
		Status: "error", Source: "system", Message: "no bounded sRGB ICC profile was found; configure --icc-profile",
	}
}

func describeICCProfile(source string, profile []byte) ColorProfileProbe {
	hash := sha256.Sum256(profile)
	return ColorProfileProbe{
		Status: "ok", Source: source, Bytes: len(profile), SHA256: hex.EncodeToString(hash[:]),
	}
}

func readICCProfile(path string) ([]byte, error) {
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	// Opening a pipe would wait for its writer, so look before opening.
	if information, err := os.Stat(canonical); err != nil {
		return nil, err
	} else if !information.Mode().IsRegular() {
		return nil, errors.New("ICC profile is not a regular file")
	}
	file, err := os.Open(canonical)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	profile, err := io.ReadAll(io.LimitReader(file, maxICCProfileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read ICC profile: %w", err)
	}
	if len(profile) > maxICCProfileBytes {
		return nil, fmt.Errorf("ICC profile exceeds %d bytes", maxICCProfileBytes)
	}
	return iccprofile.Validate(profile)
}

func probeOrientation(
	ctx context.Context,
	runner commandRunner,
	command string,
	probeDirectory string,
) (result CorpusProbe) {
	result = CorpusProbe{Name: "orientation/exif-6", Status: "error"}
	started := time.Now()
	defer func() { result.DurationMS = time.Since(started).Milliseconds() }()

	sourcePath := filepath.Join(probeDirectory, "orientation-6.jpg")
	outputPath := filepath.Join(probeDirectory, "orientation-normalized.png")
	if err := writeOrientationJPEG(sourcePath); err != nil {
		result.Message = fmt.Sprintf("create orientation fixture: %v", err)
		return result
	}
	output, err := runner.Run(ctx, command, "autorot", sourcePath, outputPath)
	if err != nil {
		result.Message = "autorotate: " + commandError(ctx, err, output, probeDirectory)
		return result
	}
	decoded, err := decodeImage(outputPath)
	if err != nil {
		result.Message = fmt.Sprintf("decode autorotated fixture: %v", err)
		return result
	}
	if decoded.Bounds().Dx() != 16 || decoded.Bounds().Dy() != 24 {
		result.Message = fmt.Sprintf("autorotated dimensions are %dx%d, want 16x24",
			decoded.Bounds().Dx(), decoded.Bounds().Dy())
		return result
	}
	wantCorners := []color.NRGBA{
		{R: 20, G: 20, B: 240, A: 255},
		{R: 240, G: 20, B: 20, A: 255},
		{R: 240, G: 240, B: 20, A: 255},
		{R: 20, G: 240, B: 20, A: 255},
	}
	points := []image.Point{{2, 2}, {13, 2}, {2, 21}, {13, 21}}
	for index, point := range points {
		actual := color.NRGBAModel.Convert(decoded.At(point.X, point.Y)).(color.NRGBA)
		if !colorNear(actual, wantCorners[index], 55) {
			result.Message = fmt.Sprintf("autorotated corner %d is rgba(%d,%d,%d,%d)",
				index, actual.R, actual.G, actual.B, actual.A)
			return result
		}
	}
	result.Status = "ok"
	result.Width = decoded.Bounds().Dx()
	result.Height = decoded.Bounds().Dy()
	return result
}

func probeAlpha(
	ctx context.Context,
	runner commandRunner,
	command string,
	probeDirectory string,
) []CorpusProbe {
	inputPath := filepath.Join(probeDirectory, "alpha.png")
	if err := writeAlphaPNG(inputPath); err != nil {
		return []CorpusProbe{{Name: "alpha/source", Status: "error", Message: fmt.Sprintf("create alpha fixture: %v", err)}}
	}

	checks := make([]CorpusProbe, 0, len(codecProbes))
	for _, codec := range codecProbes {
		if !codec.SupportsAlpha {
			continue
		}
		probe := probeCodec(ctx, runner, command, probeDirectory, inputPath, codec, 32, 24, "alpha")
		check := corpusFromCodec("alpha/preserve", codec.Name, probe)
		if probe.Status == "ok" {
			decodedPath := filepath.Join(probeDirectory, "alpha-decoded-"+codec.Name+".png")
			decoded, err := decodeImage(decodedPath)
			if err != nil {
				check.Status = "error"
				check.Message = fmt.Sprintf("decode alpha output: %v", err)
			} else {
				samples := alphaSamples(decoded)
				check.AlphaSamples = samples
				if len(samples) != 3 || samples[0] > 8 || abs(samples[1]-128) > 8 || samples[2] < 247 {
					check.Status = "error"
					check.Message = fmt.Sprintf("decoded alpha samples are %v, want approximately [0 128 255]", samples)
				}
			}
		}
		checks = append(checks, check)
	}

	checks = append(checks, probeJPEGFlatten(ctx, runner, command, probeDirectory, inputPath))
	return checks
}

func probeJPEGFlatten(
	ctx context.Context,
	runner commandRunner,
	command string,
	probeDirectory string,
	inputPath string,
) (result CorpusProbe) {
	started := time.Now()
	result = CorpusProbe{Name: "alpha/white-flatten", Codec: "jpeg", Status: "error"}
	defer func() { result.DurationMS = time.Since(started).Milliseconds() }()

	flattenedPath := filepath.Join(probeDirectory, "alpha-flattened.png")
	output, err := runner.Run(ctx, command, "flatten", inputPath, flattenedPath, "--background", "255")
	if err != nil {
		result.Message = "flatten: " + commandError(ctx, err, output, probeDirectory)
		return result
	}
	jpegSpec := codecByName("jpeg")
	probe := probeCodec(ctx, runner, command, probeDirectory, flattenedPath, jpegSpec, 32, 24, "alpha-flatten")
	result.EncodedBytes = probe.EncodedBytes
	result.SHA256 = probe.SHA256
	result.Width = probe.Width
	result.Height = probe.Height
	if probe.Status != "ok" {
		result.Message = probe.Message
		return result
	}
	decodedPath := filepath.Join(probeDirectory, "alpha-flatten-decoded-jpeg.png")
	decoded, err := decodeImage(decodedPath)
	if err != nil {
		result.Message = fmt.Sprintf("decode flattened JPEG: %v", err)
		return result
	}
	white := color.NRGBAModel.Convert(decoded.At(4, 12)).(color.NRGBA)
	blue := color.NRGBAModel.Convert(decoded.At(28, 12)).(color.NRGBA)
	if white.R < 225 || white.G < 225 || white.B < 225 ||
		blue.B < 170 || blue.R > 90 || blue.G > 90 {
		result.Message = fmt.Sprintf("flattened samples are white=(%d,%d,%d) opaque=(%d,%d,%d)",
			white.R, white.G, white.B, blue.R, blue.G, blue.B)
		return result
	}
	result.Status = "ok"
	return result
}

func probeICC(
	ctx context.Context,
	runner commandRunner,
	command string,
	probeDirectory string,
	inputPath string,
	profilePath string,
	profile ColorProfileProbe,
) []CorpusProbe {
	if profile.Status != "ok" || profilePath == "" {
		return []CorpusProbe{{Name: "icc/profile", Status: "error", Message: profile.Message}}
	}

	taggedPath := filepath.Join(probeDirectory, "icc-source.png")
	started := time.Now()
	output, err := runner.Run(ctx, command,
		"pngsave", inputPath, taggedPath, "--profile", profilePath, "--keep", "icc")
	sourceCheck := CorpusProbe{
		Name: "icc/source", Status: "error", DurationMS: time.Since(started).Milliseconds(),
		ProfileSHA256: profile.SHA256,
	}
	if err != nil {
		sourceCheck.Message = "embed ICC profile: " + iccCommandError(ctx, err, output, probeDirectory, profilePath)
		return []CorpusProbe{sourceCheck}
	}
	embedded, err := readPNGICC(taggedPath)
	if err != nil {
		sourceCheck.Message = fmt.Sprintf("read embedded source profile: %v", err)
		return []CorpusProbe{sourceCheck}
	}
	embeddedHash := sha256.Sum256(embedded)
	if got := hex.EncodeToString(embeddedHash[:]); got != profile.SHA256 {
		sourceCheck.Message = fmt.Sprintf("embedded source profile hash is %s, want %s", got, profile.SHA256)
		return []CorpusProbe{sourceCheck}
	}
	sourceCheck.Status = "ok"
	referencePath := filepath.Join(probeDirectory, "icc-reference-srgb.png")
	output, err = runner.Run(ctx, command,
		"icc_transform", taggedPath, referencePath, profilePath, "--embedded", "--depth", "8")
	if err != nil {
		sourceCheck.Status = "error"
		sourceCheck.Message = "transform source ICC profile: " + iccCommandError(ctx, err, output, probeDirectory, profilePath)
		return []CorpusProbe{sourceCheck}
	}

	checks := []CorpusProbe{sourceCheck}
	for _, codec := range codecProbes {
		probe := probeCodec(ctx, runner, command, probeDirectory, taggedPath, codec, 16, 12, "icc")
		check := corpusFromCodec("icc/preserve", codec.Name, probe)
		check.ProfileSHA256 = profile.SHA256
		if probe.Status == "ok" {
			decodedPath := filepath.Join(probeDirectory, "icc-decoded-"+codec.Name+".png")
			decodedProfile, profileErr := readPNGICC(decodedPath)
			if profileErr != nil {
				check.Status = "error"
				check.Message = fmt.Sprintf("read decoded ICC profile: %v", profileErr)
			} else {
				hash := sha256.Sum256(decodedProfile)
				outputHash := hex.EncodeToString(hash[:])
				check.OutputProfileSHA256 = outputHash
				check.ProfileEquivalent = true
				if outputHash != profile.SHA256 {
					delta, compareErr := compareICCTransform(
						ctx, runner, command, probeDirectory, inputPath,
						profilePath, referencePath, codec.Name, decodedProfile,
					)
					check.MaxChannelDelta = &delta
					if compareErr != nil {
						check.Status = "error"
						check.ProfileEquivalent = false
						check.Message = compareErr.Error()
					} else if delta > 1 {
						check.Status = "error"
						check.ProfileEquivalent = false
						check.Message = fmt.Sprintf("reconstructed ICC transform differs by %d channel levels", delta)
					}
				}
			}
		}
		checks = append(checks, check)
	}
	return checks
}

func compareICCTransform(
	ctx context.Context,
	runner commandRunner,
	command string,
	probeDirectory string,
	inputPath string,
	outputProfilePath string,
	referencePath string,
	codec string,
	candidateProfile []byte,
) (int, error) {
	candidateProfilePath := filepath.Join(probeDirectory, "icc-candidate-"+codec+".icc")
	if err := os.WriteFile(candidateProfilePath, candidateProfile, 0o600); err != nil {
		return 0, fmt.Errorf("write reconstructed ICC profile: %w", err)
	}
	candidateTaggedPath := filepath.Join(probeDirectory, "icc-candidate-"+codec+".png")
	output, err := runner.Run(ctx, command,
		"pngsave", inputPath, candidateTaggedPath, "--profile", candidateProfilePath, "--keep", "icc")
	if err != nil {
		return 0, fmt.Errorf("embed reconstructed ICC profile: %s",
			iccCommandError(ctx, err, output, probeDirectory, outputProfilePath))
	}
	candidateNormalizedPath := filepath.Join(probeDirectory, "icc-candidate-normalized-"+codec+".png")
	output, err = runner.Run(ctx, command,
		"icc_transform", candidateTaggedPath, candidateNormalizedPath, outputProfilePath,
		"--embedded", "--depth", "8")
	if err != nil {
		return 0, fmt.Errorf("transform reconstructed ICC profile: %s",
			iccCommandError(ctx, err, output, probeDirectory, outputProfilePath))
	}
	return compareImagesMaxChannelDelta(referencePath, candidateNormalizedPath)
}

func compareImagesMaxChannelDelta(firstPath, secondPath string) (int, error) {
	first, err := decodeImage(firstPath)
	if err != nil {
		return 0, fmt.Errorf("decode reference color transform: %w", err)
	}
	second, err := decodeImage(secondPath)
	if err != nil {
		return 0, fmt.Errorf("decode candidate color transform: %w", err)
	}
	if first.Bounds() != second.Bounds() {
		return 0, fmt.Errorf("color transform dimensions differ: %v and %v", first.Bounds(), second.Bounds())
	}
	maximum := 0
	for y := first.Bounds().Min.Y; y < first.Bounds().Max.Y; y++ {
		for x := first.Bounds().Min.X; x < first.Bounds().Max.X; x++ {
			left := color.NRGBAModel.Convert(first.At(x, y)).(color.NRGBA)
			right := color.NRGBAModel.Convert(second.At(x, y)).(color.NRGBA)
			for _, delta := range []int{
				abs(int(left.R) - int(right.R)),
				abs(int(left.G) - int(right.G)),
				abs(int(left.B) - int(right.B)),
				abs(int(left.A) - int(right.A)),
			} {
				if delta > maximum {
					maximum = delta
				}
			}
		}
	}
	return maximum, nil
}

func iccCommandError(ctx context.Context, err error, output []byte, probeDirectory, profilePath string) string {
	message := commandError(ctx, err, output, probeDirectory)
	if profilePath != "" {
		message = strings.ReplaceAll(message, profilePath, "<icc-profile>")
	}
	return message
}

func probeCorruptInputs(
	ctx context.Context,
	runner commandRunner,
	command string,
	probeDirectory string,
) []CorpusProbe {
	checks := make([]CorpusProbe, 0, len(codecProbes)*2)
	for _, codec := range codecProbes {
		encodedPath := filepath.Join(probeDirectory, "small-encoded"+codec.Extension)
		encoded, err := os.ReadFile(encodedPath)
		if err != nil {
			checks = append(checks, CorpusProbe{
				Name: "corrupt/source", Codec: codec.Name, Status: "error",
				Message: fmt.Sprintf("read valid fixture: %v", err),
			})
			continue
		}
		if len(encoded) < 16 {
			checks = append(checks, CorpusProbe{
				Name: "corrupt/source", Codec: codec.Name, Status: "error",
				Message: "valid fixture is unexpectedly short",
			})
			continue
		}

		malformed := append([]byte(nil), encoded...)
		switch codec.Name {
		case "jpeg-xl", "jpeg":
			malformed[1] ^= 0xff
		case "avif":
			copy(malformed[4:12], []byte("bad!xxxx"))
		case "webp", "tiff":
			copy(malformed[:4], []byte("NOPE"))
		}
		malformedPath := filepath.Join(probeDirectory, "malformed"+codec.Extension)
		if err := os.WriteFile(malformedPath, malformed, 0o600); err != nil {
			checks = append(checks, CorpusProbe{
				Name: "corrupt/malformed", Codec: codec.Name, Status: "error",
				Message: fmt.Sprintf("write malformed fixture: %v", err),
			})
		} else {
			checks = append(checks, probeInvalidDecode(
				ctx, runner, command, probeDirectory, codec, malformedPath,
				"corrupt/malformed", false,
			))
		}

		keep := len(encoded) - max(8, len(encoded)/3)
		if keep < 12 {
			keep = 12
		}
		truncatedPath := filepath.Join(probeDirectory, "truncated"+codec.Extension)
		if err := os.WriteFile(truncatedPath, encoded[:keep], 0o600); err != nil {
			checks = append(checks, CorpusProbe{
				Name: "corrupt/truncated", Codec: codec.Name, Status: "error",
				Message: fmt.Sprintf("write truncated fixture: %v", err),
			})
			continue
		}
		checks = append(checks, probeInvalidDecode(
			ctx, runner, command, probeDirectory, codec, truncatedPath,
			"corrupt/truncated", codec.Name == "jpeg-xl",
		))
	}
	return checks
}

func probeInvalidDecode(
	ctx context.Context,
	runner commandRunner,
	command string,
	probeDirectory string,
	codec codecSpec,
	inputPath string,
	name string,
	allowProgressiveDecode bool,
) CorpusProbe {
	result := CorpusProbe{Name: name, Codec: codec.Name, Status: "error"}
	decodedPath := filepath.Join(probeDirectory,
		strings.ReplaceAll(strings.TrimPrefix(name, "corrupt/"), "/", "-")+"-decoded-"+codec.Name+".png")
	started := time.Now()
	output, decodeErr := runner.Run(ctx, command,
		codec.LoadOperation, inputPath, decodedPath, "--fail-on", "truncated")
	result.DurationMS = time.Since(started).Milliseconds()
	switch {
	case decodeErr == nil && allowProgressiveDecode:
		decoded, err := decodeImage(decodedPath)
		if err != nil {
			result.Message = fmt.Sprintf("decode progressive output: %v", err)
			return result
		}
		if decoded.Bounds().Dx() != 16 || decoded.Bounds().Dy() != 12 {
			result.Message = fmt.Sprintf("progressive output dimensions are %dx%d, want 16x12",
				decoded.Bounds().Dx(), decoded.Bounds().Dy())
			return result
		}
		result.Status = "ok"
		result.Outcome = "accepted_progressive"
		result.Width = decoded.Bounds().Dx()
		result.Height = decoded.Bounds().Dy()
	case decodeErr == nil:
		result.Message = "strict decoder accepted invalid input"
	case ctx.Err() != nil:
		result.Message = ctx.Err().Error()
	case cleanDecoderRejection(decodeErr):
		result.Status = "ok"
		result.Rejected = true
		result.Outcome = "rejected"
	default:
		result.Message = "decoder terminated abnormally: " + commandError(ctx, decodeErr, output, probeDirectory)
	}
	return result
}

func cleanDecoderRejection(err error) bool {
	var exitError *exec.ExitError
	return errors.As(err, &exitError) && exitError.ExitCode() > 0
}

func probeLargeInput(
	ctx context.Context,
	runner commandRunner,
	command string,
	probeDirectory string,
) []CorpusProbe {
	inputPath := filepath.Join(probeDirectory, "large-12mp.png")
	started := time.Now()
	err := writeLargePNG(inputPath)
	source := CorpusProbe{
		Name: "large/source-12mp", Status: "error", Width: largeFixtureWidth, Height: largeFixtureHeight,
		DurationMS: time.Since(started).Milliseconds(),
	}
	if err != nil {
		source.Message = fmt.Sprintf("create large fixture: %v", err)
		return []CorpusProbe{source}
	}
	data, err := os.ReadFile(inputPath)
	if err != nil {
		source.Message = fmt.Sprintf("read large fixture: %v", err)
		return []CorpusProbe{source}
	}
	hash := sha256.Sum256(data)
	source.Status = "ok"
	source.EncodedBytes = int64(len(data))
	source.SHA256 = hex.EncodeToString(hash[:])

	checks := []CorpusProbe{source}
	for _, codec := range codecProbes {
		probe := probeCodec(ctx, runner, command, probeDirectory, inputPath, codec,
			largeFixtureWidth, largeFixtureHeight, "large")
		checks = append(checks, corpusFromCodec("large/roundtrip-12mp", codec.Name, probe))
	}
	return checks
}

func corpusFromCodec(name, codec string, probe CodecProbe) CorpusProbe {
	return CorpusProbe{
		Name: name, Codec: codec, Status: probe.Status,
		DurationMS:   probe.EncodeMS + probe.DecodeMS,
		EncodedBytes: probe.EncodedBytes, SHA256: probe.SHA256,
		Width: probe.Width, Height: probe.Height, Message: probe.Message,
	}
}

func codecByName(name string) codecSpec {
	for _, codec := range codecProbes {
		if codec.Name == name {
			return codec
		}
	}
	return codecSpec{}
}

func writeOrientationJPEG(path string) error {
	fixture := image.NewNRGBA(image.Rect(0, 0, 24, 16))
	for y := range 16 {
		for x := range 24 {
			value := color.NRGBA{R: 240, G: 20, B: 20, A: 255}
			switch {
			case x >= 12 && y < 8:
				value = color.NRGBA{R: 20, G: 240, B: 20, A: 255}
			case x < 12 && y >= 8:
				value = color.NRGBA{R: 20, G: 20, B: 240, A: 255}
			case x >= 12 && y >= 8:
				value = color.NRGBA{R: 240, G: 240, B: 20, A: 255}
			}
			fixture.SetNRGBA(x, y, value)
		}
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, fixture, &jpeg.Options{Quality: 100}); err != nil {
		return err
	}
	withOrientation, err := injectEXIFOrientation(encoded.Bytes(), 6)
	if err != nil {
		return err
	}
	return os.WriteFile(path, withOrientation, 0o600)
}

func injectEXIFOrientation(jpegData []byte, orientation uint16) ([]byte, error) {
	if len(jpegData) < 2 || jpegData[0] != 0xff || jpegData[1] != 0xd8 {
		return nil, fmt.Errorf("orientation fixture is not a JPEG")
	}
	if orientation < 1 || orientation > 8 {
		return nil, fmt.Errorf("EXIF orientation must be between 1 and 8")
	}
	payload := []byte{
		'E', 'x', 'i', 'f', 0, 0,
		'I', 'I', 42, 0, 8, 0, 0, 0,
		1, 0,
		0x12, 0x01, 3, 0, 1, 0, 0, 0,
		byte(orientation), byte(orientation >> 8), 0, 0,
		0, 0, 0, 0,
	}
	segmentLength := len(payload) + 2
	result := make([]byte, 0, len(jpegData)+len(payload)+4)
	result = append(result, jpegData[:2]...)
	result = append(result, 0xff, 0xe1, byte(segmentLength>>8), byte(segmentLength))
	result = append(result, payload...)
	result = append(result, jpegData[2:]...)
	return result, nil
}

func writeAlphaPNG(path string) error {
	fixture := image.NewNRGBA(image.Rect(0, 0, 32, 24))
	for y := range 24 {
		for x := range 32 {
			value := color.NRGBA{R: 230, G: 20, B: 180, A: 0}
			if x >= 11 && x < 22 {
				value = color.NRGBA{R: 20, G: 220, B: 40, A: 128}
			} else if x >= 22 {
				value = color.NRGBA{R: 20, G: 30, B: 230, A: 255}
			}
			fixture.SetNRGBA(x, y, value)
		}
	}
	return writePNG(path, fixture, png.DefaultCompression)
}

type deterministicLargeImage struct{}

func (deterministicLargeImage) ColorModel() color.Model { return color.NRGBAModel }
func (deterministicLargeImage) Bounds() image.Rectangle {
	return image.Rect(0, 0, largeFixtureWidth, largeFixtureHeight)
}
func (deterministicLargeImage) At(x, y int) color.Color {
	value := uint32(x)*0x9e3779b1 ^ uint32(y)*0x85ebca77 ^ uint32(x*y+1)*0xc2b2ae3d
	value ^= value >> 16
	red := uint8((x*223)/(largeFixtureWidth-1)) + uint8(value&31)
	green := uint8((y*223)/(largeFixtureHeight-1)) + uint8((value>>8)&31)
	blue := uint8(((x+y)*223)/(largeFixtureWidth+largeFixtureHeight-2)) + uint8((value>>16)&31)
	return color.NRGBA{R: red, G: green, B: blue, A: 255}
}

func writeLargePNG(path string) error {
	return writePNG(path, deterministicLargeImage{}, png.BestSpeed)
}

func writePNG(path string, source image.Image, compression png.CompressionLevel) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	encodeErr := (&png.Encoder{CompressionLevel: compression}).Encode(file, source)
	closeErr := file.Close()
	if encodeErr != nil {
		return encodeErr
	}
	return closeErr
}

func readPNGICC(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parsePNGICC(data)
}

func parsePNGICC(data []byte) ([]byte, error) {
	if len(data) < 8 || !bytes.Equal(data[:8], []byte{137, 'P', 'N', 'G', 13, 10, 26, 10}) {
		return nil, fmt.Errorf("not a PNG")
	}
	for offset := 8; offset+12 <= len(data); {
		length := int(binary.BigEndian.Uint32(data[offset : offset+4]))
		if length < 0 || length > maxICCProfileBytes || offset+12+length > len(data) {
			return nil, fmt.Errorf("invalid PNG chunk length")
		}
		chunkType := data[offset+4 : offset+8]
		chunkData := data[offset+8 : offset+8+length]
		storedCRC := binary.BigEndian.Uint32(data[offset+8+length : offset+12+length])
		checksumInput := append(append([]byte(nil), chunkType...), chunkData...)
		if crc32.ChecksumIEEE(checksumInput) != storedCRC {
			return nil, fmt.Errorf("invalid PNG chunk checksum")
		}
		if bytes.Equal(chunkType, []byte("iCCP")) {
			separator := bytes.IndexByte(chunkData, 0)
			if separator < 1 || separator > 79 || separator+2 > len(chunkData) || chunkData[separator+1] != 0 {
				return nil, fmt.Errorf("invalid PNG iCCP header")
			}
			reader, err := zlib.NewReader(bytes.NewReader(chunkData[separator+2:]))
			if err != nil {
				return nil, fmt.Errorf("open PNG iCCP stream: %w", err)
			}
			profile, readErr := io.ReadAll(io.LimitReader(reader, maxICCProfileBytes+1))
			closeErr := reader.Close()
			if readErr != nil {
				return nil, fmt.Errorf("read PNG iCCP stream: %w", readErr)
			}
			if closeErr != nil {
				return nil, fmt.Errorf("close PNG iCCP stream: %w", closeErr)
			}
			if len(profile) > maxICCProfileBytes {
				return nil, fmt.Errorf("PNG ICC profile exceeds %d bytes", maxICCProfileBytes)
			}
			return iccprofile.Validate(profile)
		}
		offset += 12 + length
	}
	return nil, fmt.Errorf("PNG has no iCCP profile")
}

func decodeImage(path string) (image.Image, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	decoded, _, decodeErr := image.Decode(file)
	closeErr := file.Close()
	if decodeErr != nil {
		return nil, decodeErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return decoded, nil
}

func alphaSamples(source image.Image) []int {
	y := source.Bounds().Min.Y + source.Bounds().Dy()/2
	xs := []int{
		source.Bounds().Min.X + 4,
		source.Bounds().Min.X + source.Bounds().Dx()/2,
		source.Bounds().Max.X - 4,
	}
	result := make([]int, 0, len(xs))
	for _, x := range xs {
		value := color.NRGBAModel.Convert(source.At(x, y)).(color.NRGBA)
		result = append(result, int(value.A))
	}
	return result
}

func colorNear(actual, expected color.NRGBA, tolerance int) bool {
	return abs(int(actual.R)-int(expected.R)) <= tolerance &&
		abs(int(actual.G)-int(expected.G)) <= tolerance &&
		abs(int(actual.B)-int(expected.B)) <= tolerance &&
		abs(int(actual.A)-int(expected.A)) <= tolerance
}

func abs(value int) int {
	if value < 0 {
		return -value
	}
	return value
}
