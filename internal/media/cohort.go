package media

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

const (
	cohortEvidenceLabel      = "synthetic_representative_media"
	cohortEvidenceVersion    = "v2"
	defaultCohortIterations  = 3
	minimumCohortIterations  = 1
	maximumCohortIterations  = 20
	cohortFixtureWidth       = 4000
	cohortFixtureHeight      = 3000
	cohortMaximumSourceBytes = int64(512 << 20)
)

const (
	CohortTargetProfileRecommended  = "recommended"
	CohortTargetProfileBrowsingJPEG = "browsing-jpeg"
)

// CohortReport records a bounded, repeatable local media qualification. The
// synthetic fixture facts are deliberately explicit so they cannot be
// confused with an authorized camera-library throughput result.
type CohortReport struct {
	Status        string               `json:"status"`
	Evidence      string               `json:"evidence"`
	Version       string               `json:"version"`
	TargetProfile string               `json:"target_profile"`
	Iterations    int                  `json:"iterations"`
	Encoder       CohortEncoder        `json:"encoder"`
	Sources       []CohortSourceReport `json:"sources"`
}

// Healthy reports whether every generated source completed qualification. An
// optional RAW fixture is deliberately allowed to remain not_run.
func (report CohortReport) Healthy() bool { return report.Status == "ok" }

// CohortEncoder identifies the encoder stack, not a caller-selected command
// path.
type CohortEncoder struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// CohortSourceReport is a path-free source result. The bytes/dimensions of an
// optional RAW fixture are safe immutable facts; its hash and filename remain
// private to the local qualification process.
type CohortSourceReport struct {
	Class                               string              `json:"class"`
	Format                              string              `json:"format"`
	Status                              string              `json:"status"`
	Reason                              string              `json:"reason,omitempty"`
	Bytes                               int64               `json:"bytes"`
	Width                               int                 `json:"width"`
	Height                              int                 `json:"height"`
	SampleCount                         int                 `json:"sample_count"`
	SourceCopyCount                     int                 `json:"source_copy_count"`
	DecodeNormalizationCommandCount     int                 `json:"decode_normalization_command_count"`
	TargetCount                         int                 `json:"target_count"`
	OutputBytes                         int64               `json:"output_bytes"`
	ConfiguredDecodeMemoryEstimateBytes int64               `json:"configured_decode_memory_estimate_bytes"`
	ObservedTemporaryHighWaterBytes     int64               `json:"observed_temporary_high_water_bytes"`
	ChildUserCPUMS                      int64               `json:"child_user_cpu_ms"`
	ChildSystemCPUMS                    int64               `json:"child_system_cpu_ms"`
	Stages                              []CohortStageReport `json:"stages"`
}

// CohortStageReport contains the raw, bounded samples and summary values for
// one shared-source or output stage. Millisecond fields are always present:
// zero means a measured duration below one millisecond, never "missing".
type CohortStageReport struct {
	Name             string               `json:"name"`
	SampleCount      int                  `json:"sample_count"`
	Samples          []CohortTimingSample `json:"samples"`
	WallP50MS        int64                `json:"wall_p50_ms"`
	WallP95MS        int64                `json:"wall_p95_ms"`
	ChildUserCPUMS   int64                `json:"child_user_cpu_ms"`
	ChildSystemCPUMS int64                `json:"child_system_cpu_ms"`
}

// CohortTimingSample contains one whole-millisecond wall sample and aggregate
// child CPU time from the supervised commands issued during that stage.
type CohortTimingSample struct {
	Iteration        int   `json:"iteration"`
	WallMS           int64 `json:"wall_ms"`
	ChildUserCPUMS   int64 `json:"child_user_cpu_ms"`
	ChildSystemCPUMS int64 `json:"child_system_cpu_ms"`
}

type cohortFixture struct {
	class  string
	format string
	path   string
	bytes  int64
	sha256 string
	width  int
	height int
	image  imageformat.Format
}

type cohortTarget struct {
	name   string
	target DerivativeBatchTarget
}

type childCommandMeasurement struct {
	userMS    int64
	systemMS  int64
	operation string
}

type childCPUCommandRunner interface {
	RunWithChildCPU(context.Context, string, ...string) ([]byte, childCommandMeasurement, error)
}

// measuredCommandRunner observes only duration/CPU counters. It deliberately
// retains neither command arguments nor output, so a report cannot expose
// temporary or operator-provided paths.
type measuredCommandRunner struct {
	runner commandRunner

	mu      sync.Mutex
	records []childCommandMeasurement
}

func newMeasuredCommandRunner(runner commandRunner) *measuredCommandRunner {
	return &measuredCommandRunner{runner: runner}
}

func (runner *measuredCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	var (
		output      []byte
		measurement childCommandMeasurement
		err         error
	)
	if measured, ok := runner.runner.(childCPUCommandRunner); ok {
		output, measurement, err = measured.RunWithChildCPU(ctx, name, args...)
	} else {
		output, err = runner.runner.Run(ctx, name, args...)
	}
	measurement.operation = cohortCommandOperation(args)
	runner.mu.Lock()
	runner.records = append(runner.records, measurement)
	runner.mu.Unlock()
	return output, err
}

func cohortCommandOperation(args []string) string {
	if len(args) == 0 {
		return ""
	}
	switch args[0] {
	case "autorot", "thumbnail", "crop", "avg", "heifsave", "jxlsave":
		return args[0]
	default:
		return ""
	}
}

func (runner *measuredCommandRunner) mark() int {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	return len(runner.records)
}

func (runner *measuredCommandRunner) measurementsSince(mark int) childCommandMeasurement {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	var result childCommandMeasurement
	if mark < 0 {
		mark = 0
	}
	for _, measurement := range runner.records[mark:] {
		result.userMS += measurement.userMS
		result.systemMS += measurement.systemMS
	}
	return result
}

func (runner *measuredCommandRunner) callsSince(mark int, operation string) int {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if mark < 0 {
		mark = 0
	}
	count := 0
	for _, measurement := range runner.records[mark:] {
		if measurement.operation == operation {
			count++
		}
	}
	return count
}

// measuredExecCommandRunner matches the ordinary doctor runner's bounded
// stdout/stderr behavior while privately recording child CPU time. Normal
// doctor execution continues to use execCommandRunner unchanged.
type measuredExecCommandRunner struct{}

func (measuredExecCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	output, _, err := (measuredExecCommandRunner{}).RunWithChildCPU(ctx, name, args...)
	return output, err
}

func (measuredExecCommandRunner) RunWithChildCPU(ctx context.Context, name string, args ...string) ([]byte, childCommandMeasurement, error) {
	command := exec.CommandContext(ctx, name, args...)
	command.Dir = "/"
	command.Env = nativeRuntimeEnvironment()
	outputLimit := maxDoctorCommandOutput
	if len(args) > 0 && args[0] == "--capture-metadata" {
		outputLimit = maximumRawCaptureOutput
	}
	output := newBoundedOutput(outputLimit)
	command.Stdout = output
	command.Stderr = output
	err := command.Run()
	measurement := childCommandMeasurement{}
	if state := command.ProcessState; state != nil {
		measurement.userMS = state.UserTime().Milliseconds()
		measurement.systemMS = state.SystemTime().Milliseconds()
	}
	return output.Bytes(), measurement, err
}

// ValidCohortIterations reports whether an explicit cohort iteration count is
// inside the fixed, local qualification bound.
func ValidCohortIterations(iterations int) bool {
	return iterations >= minimumCohortIterations && iterations <= maximumCohortIterations
}

func cohortIterations(iterations int) int {
	if iterations == 0 {
		return defaultCohortIterations
	}
	return iterations
}

// ValidCohortTargetProfile accepts an empty API value as the recommended default.
func ValidCohortTargetProfile(profile string) bool {
	return profile == "" || profile == CohortTargetProfileRecommended || profile == CohortTargetProfileBrowsingJPEG
}

func normalizedCohortTargetProfile(profile string) string {
	if profile == CohortTargetProfileBrowsingJPEG {
		return CohortTargetProfileBrowsingJPEG
	}
	return CohortTargetProfileRecommended
}

func cohortTargetProfileProblem(options DoctorOptions) string {
	if !ValidCohortTargetProfile(options.CohortTargetProfile) {
		return "cohort target profile is invalid"
	}
	if normalizedCohortTargetProfile(options.CohortTargetProfile) == CohortTargetProfileBrowsingJPEG && options.CohortIncludeLightbox {
		return "lightbox cannot be combined with the browsing-jpeg target profile"
	}
	return ""
}

func invalidCohortReport(options DoctorOptions, reason string) CohortReport {
	return CohortReport{
		Status:        "error",
		Evidence:      cohortEvidenceLabel,
		Version:       cohortEvidenceVersion,
		TargetProfile: normalizedCohortTargetProfile(options.CohortTargetProfile),
		Iterations:    cohortIterations(options.CohortIterations),
		Encoder:       CohortEncoder{Name: "libvips"},
		Sources:       appendCohortNotRunSources(nil, reason),
	}
}

func probeCohort(
	ctx context.Context,
	options DoctorOptions,
	runner *measuredCommandRunner,
	encoderVersion string,
	directory string,
) CohortReport {
	iterations := cohortIterations(options.CohortIterations)
	report := CohortReport{
		Status:        "error",
		Evidence:      cohortEvidenceLabel,
		Version:       cohortEvidenceVersion,
		TargetProfile: normalizedCohortTargetProfile(options.CohortTargetProfile),
		Iterations:    iterations,
		Encoder:       CohortEncoder{Name: "libvips", Version: encoderVersion},
		Sources:       make([]CohortSourceReport, 0, 7),
	}
	if reason := cohortTargetProfileProblem(options); reason != "" {
		return invalidCohortReport(options, reason)
	}
	if runner == nil || !ValidCohortIterations(iterations) || ctx == nil || ctx.Err() != nil {
		report.Sources = appendCohortNotRunSources(report.Sources, "cohort qualification parameters are invalid")
		return report
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		report.Sources = appendCohortNotRunSources(report.Sources, "cohort temporary storage is unavailable")
		return report
	}
	rawPath := strings.TrimSpace(options.CohortRawFixture)
	var raw cohortFixture
	if rawPath != "" {
		var rawProblem string
		raw, rawProblem = prepareCohortRawFixture(ctx, options, runner, directory)
		if rawProblem != "" {
			for _, class := range cohortSyntheticClasses() {
				report.Sources = append(report.Sources, CohortSourceReport{
					Class: class, Format: cohortFormatForClass(class), Status: "not_run", Reason: "optional RAW fixture was rejected", Stages: []CohortStageReport{},
				})
			}
			report.Sources = append(report.Sources, CohortSourceReport{
				Class: "raw", Format: "raw", Status: "error", Reason: rawProblem, Stages: []CohortStageReport{},
			})
			return report
		}
	}

	fixtures, fixtureProblems := prepareCohortFixtures(ctx, runner, options.VIPSCommand, directory)
	targets, err := cohortTargets(report.TargetProfile, options.CohortIncludeLightbox)
	if err != nil {
		report.Sources = appendCohortNotRunSources(report.Sources, "cohort derivative targets are unavailable")
		return report
	}
	for _, class := range cohortSyntheticClasses() {
		fixture, ok := fixtures[class]
		if !ok {
			report.Sources = append(report.Sources, CohortSourceReport{
				Class: class, Format: cohortFormatForClass(class), Status: "error", Reason: fixtureProblems[class], Stages: []CohortStageReport{},
			})
			continue
		}
		report.Sources = append(report.Sources, qualifyCohortFixture(ctx, options, runner, directory, fixture, targets, iterations))
	}
	if rawPath == "" {
		report.Sources = append(report.Sources, CohortSourceReport{
			Class: "raw", Format: "raw", Status: "not_run", Reason: "no optional RAW fixture was supplied", Stages: []CohortStageReport{},
		})
	} else {
		report.Sources = append(report.Sources, qualifyCohortFixture(ctx, options, runner, directory, raw, targets, iterations))
	}

	report.Status = "ok"
	for _, source := range report.Sources {
		if source.Status == "error" {
			report.Status = "error"
			break
		}
	}
	return report
}

func appendCohortNotRunSources(sources []CohortSourceReport, reason string) []CohortSourceReport {
	for _, class := range append(cohortSyntheticClasses(), "raw") {
		sources = append(sources, CohortSourceReport{
			Class: class, Format: cohortFormatForClass(class), Status: "not_run", Reason: reason, Stages: []CohortStageReport{},
		})
	}
	return sources
}

func cohortSyntheticClasses() []string {
	return []string{"jpeg", "png", "avif", "jxl", "tiff", "bigtiff"}
}

func cohortFormatForClass(class string) string {
	switch class {
	case "jpeg":
		return "jpeg"
	case "png":
		return "png"
	case "avif":
		return "avif"
	case "jxl":
		return "jxl"
	case "tiff", "bigtiff":
		return "tiff"
	default:
		return "raw"
	}
}

func prepareCohortFixtures(ctx context.Context, runner *measuredCommandRunner, command, directory string) (map[string]cohortFixture, map[string]string) {
	fixtures := make(map[string]cohortFixture, 6)
	problems := make(map[string]string, 6)
	fixtureDirectory := filepath.Join(directory, "fixtures")
	if err := os.MkdirAll(fixtureDirectory, 0o700); err != nil {
		for _, class := range cohortSyntheticClasses() {
			problems[class] = "synthetic fixture storage is unavailable"
		}
		return fixtures, problems
	}
	jpegPath := filepath.Join(fixtureDirectory, "synthetic.jpg")
	pngPath := filepath.Join(fixtureDirectory, "synthetic.png")
	if err := writeCohortRasterFixtures(ctx, jpegPath, pngPath); err != nil {
		for _, class := range []string{"jpeg", "png", "avif", "jxl"} {
			problems[class] = "synthetic raster fixture generation failed"
		}
	} else {
		if fixture, err := cohortFixtureFromFile(ctx, "jpeg", "jpeg", jpegPath, imageformat.FormatJPEG); err != nil {
			problems["jpeg"] = "synthetic JPEG fixture validation failed"
		} else {
			fixtures["jpeg"] = fixture
		}
		if fixture, err := cohortFixtureFromFile(ctx, "png", "png", pngPath, imageformat.FormatPNG); err != nil {
			problems["png"] = "synthetic PNG fixture validation failed"
		} else {
			fixtures["png"] = fixture
		}
		if _, ok := fixtures["jpeg"]; ok {
			for _, derivation := range []struct {
				class, format, destination string
				spec                       string
				image                      imageformat.Format
			}{
				{"avif", "avif", filepath.Join(fixtureDirectory, "synthetic.avif"), "[Q=55,compression=av1,bitdepth=10,effort=6]", imageformat.FormatAVIF},
				{"jxl", "jxl", filepath.Join(fixtureDirectory, "synthetic.jxl"), "[Q=88,effort=7,lossless=false]", imageformat.FormatJXL},
			} {
				if err := deriveCohortFixture(ctx, runner, command, jpegPath, derivation.destination, derivation.spec); err != nil {
					problems[derivation.class] = "synthetic " + strings.ToUpper(derivation.format) + " fixture generation failed"
					continue
				}
				fixture, err := cohortFixtureFromFile(ctx, derivation.class, derivation.format, derivation.destination, derivation.image)
				if err != nil {
					problems[derivation.class] = "synthetic " + strings.ToUpper(derivation.format) + " fixture validation failed"
					continue
				}
				fixtures[derivation.class] = fixture
			}
		} else {
			problems["avif"] = "synthetic JPEG fixture is unavailable"
			problems["jxl"] = "synthetic JPEG fixture is unavailable"
		}
	}
	for _, config := range []struct {
		class string
		path  string
		big   bool
	}{
		{"tiff", filepath.Join(fixtureDirectory, "synthetic.tif"), false},
		{"bigtiff", filepath.Join(fixtureDirectory, "synthetic-big.tif"), true},
	} {
		if err := writeCohortTIFF(ctx, config.path, config.big, cohortFixtureWidth, cohortFixtureHeight); err != nil {
			problems[config.class] = "synthetic TIFF fixture generation failed"
			continue
		}
		fixture, err := cohortFixtureFromFile(ctx, config.class, "tiff", config.path, imageformat.FormatTIFF)
		if err != nil {
			problems[config.class] = "synthetic TIFF fixture validation failed"
			continue
		}
		fixtures[config.class] = fixture
	}
	return fixtures, problems
}

func writeCohortRasterFixtures(ctx context.Context, jpegPath, pngPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	imageData := image.NewNRGBA(image.Rect(0, 0, cohortFixtureWidth, cohortFixtureHeight))
	for y := 0; y < cohortFixtureHeight; y++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		for x := 0; x < cohortFixtureWidth; x++ {
			imageData.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x*17 + y*3) & 0xff),
				G: uint8((x*5 + y*11) & 0xff),
				B: uint8((x*7 + y*13) & 0xff),
				A: 255,
			})
		}
	}
	if err := writeCohortJPEG(jpegPath, imageData); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return writeCohortPNG(pngPath, imageData)
}

func writeCohortJPEG(path string, imageData image.Image) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	encodeErr := jpeg.Encode(file, imageData, &jpeg.Options{Quality: 88})
	closeErr := file.Close()
	if encodeErr != nil {
		return encodeErr
	}
	return closeErr
}

func writeCohortPNG(path string, imageData image.Image) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	encodeErr := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(file, imageData)
	closeErr := file.Close()
	if encodeErr != nil {
		return encodeErr
	}
	return closeErr
}

func deriveCohortFixture(ctx context.Context, runner *measuredCommandRunner, command, inputPath, outputPath, options string) error {
	// The generic copy operation selects the saver from the output suffix and
	// parses bracketed saver options. Direct heifsave/jxlsave commands instead
	// require CLI flags and may treat the bracket text as a literal filename.
	if _, err := runner.Run(ctx, command, "copy", inputPath, outputPath+options); err != nil {
		return err
	}
	info, err := os.Lstat(outputPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > cohortMaximumSourceBytes {
		return fmt.Errorf("derived fixture is invalid")
	}
	return nil
}

func cohortFixtureFromFile(ctx context.Context, class, format, path string, formatID imageformat.Format) (cohortFixture, error) {
	bytes, digest, err := cohortFileDigest(ctx, path, cohortMaximumSourceBytes)
	if err != nil {
		return cohortFixture{}, err
	}
	return cohortFixture{
		class: class, format: format, path: path, bytes: bytes, sha256: digest,
		width: cohortFixtureWidth, height: cohortFixtureHeight, image: formatID,
	}, nil
}

func writeCohortTIFF(ctx context.Context, path string, bigTIFF bool, width, height int) (result error) {
	if width < 1 || height < 1 || int64(width) > int64(^uint32(0)) || int64(height) > int64(^uint32(0)) {
		return fmt.Errorf("synthetic TIFF dimensions are invalid")
	}
	pixelBytes := int64(width) * int64(height) * 3
	if pixelBytes < 1 || pixelBytes > cohortMaximumSourceBytes {
		return fmt.Errorf("synthetic TIFF size is invalid")
	}
	header, err := cohortTIFFHeader(bigTIFF, uint32(width), uint32(height), uint64(pixelBytes))
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := file.Close(); result == nil && closeErr != nil {
			result = closeErr
		}
	}()
	if _, err := file.Write(header); err != nil {
		return err
	}
	chunk := make([]byte, 64<<10)
	var written int64
	for written < pixelBytes {
		if err := ctx.Err(); err != nil {
			return err
		}
		for index := range chunk {
			chunk[index] = byte((written + int64(index)*17) & 0xff)
		}
		remaining := pixelBytes - written
		count := int64(len(chunk))
		if remaining < count {
			count = remaining
		}
		writtenNow, writeErr := file.Write(chunk[:count])
		written += int64(writtenNow)
		if writeErr != nil {
			return writeErr
		}
		if writtenNow == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func cohortTIFFHeader(bigTIFF bool, width, height uint32, pixelBytes uint64) ([]byte, error) {
	const entries = 11
	if !bigTIFF {
		const (
			ifdOffset   = 8
			bitsOffset  = ifdOffset + 2 + entries*12 + 4
			pixelOffset = bitsOffset + 6
		)
		if pixelBytes > uint64(^uint32(0)) {
			return nil, fmt.Errorf("classic TIFF pixel size is invalid")
		}
		header := make([]byte, pixelOffset)
		copy(header[:2], "II")
		binary.LittleEndian.PutUint16(header[2:], 42)
		binary.LittleEndian.PutUint32(header[4:], ifdOffset)
		binary.LittleEndian.PutUint16(header[ifdOffset:], entries)
		entryOffset := ifdOffset + 2
		putClassicTIFFEntry := func(tag, typeID uint16, count, value uint32) {
			binary.LittleEndian.PutUint16(header[entryOffset:], tag)
			binary.LittleEndian.PutUint16(header[entryOffset+2:], typeID)
			binary.LittleEndian.PutUint32(header[entryOffset+4:], count)
			binary.LittleEndian.PutUint32(header[entryOffset+8:], value)
			entryOffset += 12
		}
		putClassicTIFFEntry(256, 4, 1, width)
		putClassicTIFFEntry(257, 4, 1, height)
		putClassicTIFFEntry(258, 3, 3, bitsOffset)
		putClassicTIFFEntry(259, 3, 1, 1)
		putClassicTIFFEntry(262, 3, 1, 2)
		putClassicTIFFEntry(273, 4, 1, pixelOffset)
		putClassicTIFFEntry(274, 3, 1, 1)
		putClassicTIFFEntry(277, 3, 1, 3)
		putClassicTIFFEntry(278, 4, 1, height)
		putClassicTIFFEntry(279, 4, 1, uint32(pixelBytes))
		putClassicTIFFEntry(284, 3, 1, 1)
		binary.LittleEndian.PutUint16(header[bitsOffset:], 8)
		binary.LittleEndian.PutUint16(header[bitsOffset+2:], 8)
		binary.LittleEndian.PutUint16(header[bitsOffset+4:], 8)
		return header, nil
	}
	const (
		ifdOffset   = 16
		pixelOffset = 256
	)
	header := make([]byte, pixelOffset)
	copy(header[:2], "II")
	binary.LittleEndian.PutUint16(header[2:], 43)
	binary.LittleEndian.PutUint16(header[4:], 8)
	binary.LittleEndian.PutUint16(header[6:], 0)
	binary.LittleEndian.PutUint64(header[8:], ifdOffset)
	binary.LittleEndian.PutUint64(header[ifdOffset:], entries)
	entryOffset := ifdOffset + 8
	putBigTIFFEntry := func(tag, typeID uint16, count, value uint64) {
		binary.LittleEndian.PutUint16(header[entryOffset:], tag)
		binary.LittleEndian.PutUint16(header[entryOffset+2:], typeID)
		binary.LittleEndian.PutUint64(header[entryOffset+4:], count)
		binary.LittleEndian.PutUint64(header[entryOffset+12:], value)
		entryOffset += 20
	}
	putBigTIFFEntry(256, 4, 1, uint64(width))
	putBigTIFFEntry(257, 4, 1, uint64(height))
	// BigTIFF's value field is eight bytes, so three SHORT values fit inline.
	// Treating this as an offset (as classic TIFF must) makes the fixture claim
	// nonsensical 252/0/0 bit samples and never exercises a valid BigTIFF decode.
	putBigTIFFEntry(258, 3, 3, uint64(8)|(uint64(8)<<16)|(uint64(8)<<32))
	putBigTIFFEntry(259, 3, 1, 1)
	putBigTIFFEntry(262, 3, 1, 2)
	putBigTIFFEntry(273, 16, 1, pixelOffset)
	putBigTIFFEntry(274, 3, 1, 1)
	putBigTIFFEntry(277, 3, 1, 3)
	putBigTIFFEntry(278, 4, 1, uint64(height))
	putBigTIFFEntry(279, 16, 1, pixelBytes)
	putBigTIFFEntry(284, 3, 1, 1)
	return header, nil
}

func prepareCohortRawFixture(ctx context.Context, options DoctorOptions, runner *measuredCommandRunner, directory string) (cohortFixture, string) {
	rawPath := strings.TrimSpace(options.CohortRawFixture)
	if rawPath == "" {
		return cohortFixture{}, "no optional RAW fixture was supplied"
	}
	format, err := cohortRawFormat(rawPath)
	if err != nil {
		return cohortFixture{}, safeCohortRawError(err)
	}
	file, err := openProtectedCohortRaw(rawPath)
	if err != nil {
		return cohortFixture{}, safeCohortRawError(err)
	}
	defer file.Close()
	bytes, err := boundedRegularFileSize(file, cohortMaximumSourceBytes)
	if err != nil {
		return cohortFixture{}, safeCohortRawError(err)
	}
	privatePath := filepath.Join(directory, "authorized-raw")
	digest, err := copyAndDigestCohortRaw(ctx, file, privatePath, bytes)
	if err != nil {
		return cohortFixture{}, safeCohortRawError(err)
	}
	privateFile, err := os.Open(privatePath)
	if err != nil {
		return cohortFixture{}, "private RAW fixture could not be opened"
	}
	defer privateFile.Close()
	inspectionRoot := filepath.Join(directory, "raw-inspection")
	if err := os.MkdirAll(inspectionRoot, 0o700); err != nil {
		return cohortFixture{}, "RAW inspection temporary storage is unavailable"
	}
	rawCaptureCommand, _ := libRawCapabilitiesCommand(options.VIPSCommand, options.LibRawCapabilitiesCommand)
	inspector, err := newVIPSInspector(InspectionOptions{
		RawCaptureMetadataCommand: rawCaptureCommand,
		VIPSCommand:               options.VIPSCommand, VIPSHeaderCommand: cohortVIPSHeaderCommand(options.VIPSCommand),
		MaximumBytes: cohortMaximumSourceBytes, TemporaryRoot: inspectionRoot,
	}, runner)
	if err != nil {
		return cohortFixture{}, "RAW inspection is unavailable"
	}
	inspection, err := inspector.Inspect(ctx, InspectionSource{Reader: privateFile, Bytes: bytes, SHA256: digest, Format: format})
	if err != nil {
		return cohortFixture{}, safeCohortInspectionError(err)
	}
	return cohortFixture{
		class: "raw", format: rawFormatName(format), path: privatePath, bytes: bytes, sha256: digest,
		width: inspection.Width, height: inspection.Height, image: format,
	}, ""
}

func validateCohortRawFixture(ctx context.Context, path string) (imageformat.Format, int64, string, error) {
	format, err := cohortRawFormat(path)
	if err != nil {
		return imageformat.FormatUnknown, 0, "", err
	}
	file, err := openProtectedCohortRaw(path)
	if err != nil {
		return imageformat.FormatUnknown, 0, "", err
	}
	defer file.Close()
	bytes, err := boundedRegularFileSize(file, cohortMaximumSourceBytes)
	if err != nil {
		return imageformat.FormatUnknown, 0, "", err
	}
	digest, err := cohortReaderDigest(ctx, file, bytes)
	if err != nil {
		return imageformat.FormatUnknown, 0, "", err
	}
	return format, bytes, digest, nil
}

func cohortRawFormat(path string) (imageformat.Format, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return imageformat.FormatUnknown, fmt.Errorf("external RAW fixture must be an absolute canonical path")
	}
	descriptor, ok := imageformat.FromFilename(filepath.Base(path))
	if !ok || !descriptor.Raw {
		return imageformat.FormatUnknown, fmt.Errorf("external RAW fixture extension is not allowed")
	}
	return descriptor.Format, nil
}

func boundedRegularFileSize(file *os.File, maximumBytes int64) (int64, error) {
	if file == nil {
		return 0, fmt.Errorf("external RAW fixture must be a regular file")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return 0, fmt.Errorf("external RAW fixture must be a regular file")
	}
	if info.Size() < 1 {
		return 0, fmt.Errorf("external RAW fixture is empty")
	}
	if info.Size() > maximumBytes {
		return 0, fmt.Errorf("external RAW fixture exceeds the qualification byte limit")
	}
	return info.Size(), nil
}

func cohortReaderDigest(ctx context.Context, file *os.File, expectedBytes int64) (string, error) {
	if file == nil || expectedBytes < 1 {
		return "", fmt.Errorf("external RAW fixture is invalid")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	hash := sha256.New()
	written, err := copyCohortBytes(ctx, hash, file, expectedBytes)
	if err != nil {
		return "", err
	}
	if written != expectedBytes {
		return "", fmt.Errorf("external RAW fixture changed during qualification")
	}
	var extra [1]byte
	if count, readErr := file.Read(extra[:]); count != 0 || (readErr != nil && readErr != io.EOF) {
		return "", fmt.Errorf("external RAW fixture changed during qualification")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func copyAndDigestCohortRaw(ctx context.Context, source *os.File, destination string, expectedBytes int64) (digest string, result error) {
	if source == nil || expectedBytes < 1 {
		return "", fmt.Errorf("external RAW fixture is invalid")
	}
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer func() {
		if closeErr := output.Close(); result == nil && closeErr != nil {
			result = closeErr
		}
		if result != nil {
			_ = os.Remove(destination)
		}
	}()
	hash := sha256.New()
	written, err := copyCohortBytes(ctx, io.MultiWriter(output, hash), source, expectedBytes)
	if err != nil {
		return "", err
	}
	if written != expectedBytes {
		return "", fmt.Errorf("external RAW fixture changed during qualification")
	}
	var extra [1]byte
	if count, readErr := source.Read(extra[:]); count != 0 || (readErr != nil && readErr != io.EOF) {
		return "", fmt.Errorf("external RAW fixture changed during qualification")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func copyCohortBytes(ctx context.Context, destination io.Writer, source io.Reader, expectedBytes int64) (int64, error) {
	buffer := make([]byte, 64<<10)
	var total int64
	for total < expectedBytes {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		remaining := expectedBytes - total
		chunk := int64(len(buffer))
		if remaining < chunk {
			chunk = remaining
		}
		read, readErr := source.Read(buffer[:chunk])
		if read > 0 {
			written, writeErr := destination.Write(buffer[:read])
			total += int64(written)
			if writeErr != nil {
				return total, writeErr
			}
			if written != read {
				return total, io.ErrShortWrite
			}
		}
		if readErr != nil {
			if readErr == io.EOF && total == expectedBytes {
				break
			}
			return total, readErr
		}
		if read == 0 {
			return total, io.ErrNoProgress
		}
	}
	return total, nil
}

func safeCohortRawError(err error) string {
	if errorsIsContext(err) {
		return "cohort qualification was cancelled"
	}
	if err == nil {
		return "external RAW fixture is invalid"
	}
	message := err.Error()
	switch {
	case strings.Contains(message, "absolute canonical"):
		return "external RAW fixture must be an absolute regular file"
	case strings.Contains(message, "extension"):
		return "external RAW fixture extension is not allowed"
	case strings.Contains(message, "exceeds"):
		return "external RAW fixture exceeds the qualification byte limit"
	default:
		return "external RAW fixture is invalid"
	}
}

func safeCohortInspectionError(err error) string {
	if errorsIsContext(err) {
		return "cohort qualification was cancelled"
	}
	_, message, _ := ClassifyInspectionError(err)
	return message
}

func errorsIsContext(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func cohortFileDigest(ctx context.Context, path string, maximumBytes int64) (int64, string, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return 0, "", fmt.Errorf("fixture is not a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer file.Close()
	after, err := file.Stat()
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(before, after) {
		return 0, "", fmt.Errorf("fixture changed while opening")
	}
	hash := sha256.New()
	buffer := make([]byte, 64<<10)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, "", err
		}
		read, readErr := file.Read(buffer)
		if read > 0 {
			total += int64(read)
			if total > maximumBytes {
				return 0, "", fmt.Errorf("fixture exceeds limit")
			}
			if _, err := hash.Write(buffer[:read]); err != nil {
				return 0, "", err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return 0, "", readErr
		}
	}
	if total < 1 {
		return 0, "", fmt.Errorf("fixture is empty")
	}
	return total, hex.EncodeToString(hash.Sum(nil)), nil
}

func rawFormatName(format imageformat.Format) string {
	switch format {
	case imageformat.FormatNEF:
		return "nef"
	case imageformat.FormatDNG:
		return "dng"
	case imageformat.FormatCR2:
		return "cr2"
	case imageformat.FormatCR3:
		return "cr3"
	case imageformat.FormatARW:
		return "arw"
	case imageformat.FormatRAF:
		return "raf"
	case imageformat.FormatORF:
		return "orf"
	case imageformat.FormatRW2:
		return "rw2"
	default:
		return "raw"
	}
}

func cohortVIPSHeaderCommand(command string) string {
	command = strings.TrimSpace(command)
	if filepath.Base(filepath.Clean(command)) == "carlina-vips" {
		return filepath.Join(filepath.Dir(command), "carlina-vipsheader")
	}
	return "vipsheader"
}

func cohortTargets(profile string, includeLightbox bool) ([]cohortTarget, error) {
	if !ValidCohortTargetProfile(profile) {
		return nil, fmt.Errorf("cohort target profile is invalid")
	}
	profile = normalizedCohortTargetProfile(profile)
	if profile == CohortTargetProfileBrowsingJPEG && includeLightbox {
		return nil, fmt.Errorf("lightbox cannot be combined with the browsing-jpeg target profile")
	}
	definition, err := derivativepolicy.Build(derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
	if err != nil {
		return nil, err
	}
	recipeByKey := make(map[string]derivativepolicy.RecipeSpec, len(definition.Recipes))
	for _, recipe := range definition.Recipes {
		recipeByKey[recipe.Key] = recipe
	}
	formatByKey := make(map[derivativepolicy.OutputFormat]derivativepolicy.FormatSpec, len(definition.Formats))
	for _, format := range definition.Formats {
		formatByKey[format.Key] = format
	}
	type targetRequest struct {
		name   string
		recipe string
		format derivativepolicy.OutputFormat
	}
	var requested []targetRequest
	switch profile {
	case CohortTargetProfileRecommended:
		requested = []targetRequest{
			{"catalogue_jpeg_768", "catalogue", derivativepolicy.FormatJPEG},
			{"browsing_avif_2560", "screen", derivativepolicy.FormatAVIF},
		}
		if includeLightbox {
			requested = append(requested, targetRequest{"full_screen_avif_1440", "lightbox", derivativepolicy.FormatAVIF})
		}
	case CohortTargetProfileBrowsingJPEG:
		requested = []targetRequest{
			{"catalogue_jpeg_768", "catalogue", derivativepolicy.FormatJPEG},
			{"dense_jpeg_320", "dense", derivativepolicy.FormatJPEG},
			{"micro_jpeg_96", "micro", derivativepolicy.FormatJPEG},
		}
	}
	targets := make([]cohortTarget, 0, len(requested))
	for _, requestedTarget := range requested {
		recipe, recipeOK := recipeByKey[requestedTarget.recipe]
		format, formatOK := formatByKey[requestedTarget.format]
		if !recipeOK || !formatOK {
			return nil, fmt.Errorf("recommended target is unavailable")
		}
		var effort *int
		if format.HasEffort {
			effort = new(int)
			*effort = format.Effort
		}
		targets = append(targets, cohortTarget{name: requestedTarget.name, target: DerivativeBatchTarget{
			Recipe: DerivativeRecipe{Key: recipe.Key, Width: recipe.Width, Height: recipe.Height, Fit: recipe.Fit, AllowUpscale: recipe.AllowUpscale},
			Format: DerivativeFormat{Key: string(format.Key), MediaType: format.MediaType, Extension: format.Extension, Quality: format.Quality,
				Effort: effort, Lossless: format.Lossless, Progressive: format.Progressive},
			Focal: FocalPoint{X: 0.5, Y: 0.5},
		}})
	}
	return targets, nil
}

func qualifyCohortFixture(
	ctx context.Context,
	options DoctorOptions,
	runner *measuredCommandRunner,
	directory string,
	fixture cohortFixture,
	targets []cohortTarget,
	iterations int,
) CohortSourceReport {
	report := CohortSourceReport{
		Class: fixture.class, Format: fixture.format, Status: "error", Bytes: fixture.bytes, Width: fixture.width, Height: fixture.height,
		Stages: make([]CohortStageReport, 0, 1+len(targets)),
	}
	memoryEstimate, err := EstimateDerivativeDecodeMemory(fixture.width, fixture.height)
	if err != nil {
		report.Reason = "configured decode memory estimate is unavailable"
		return report
	}
	report.ConfiguredDecodeMemoryEstimateBytes = memoryEstimate
	stageSamples := make(map[string][]CohortTimingSample, 1+len(targets))
	stageOrder := make([]string, 0, 1+len(targets))
	stageOrder = append(stageOrder, "shared_source")
	plannedTargets := make([]DerivativeBatchTarget, len(targets))
	for index, target := range targets {
		stageOrder = append(stageOrder, target.name)
		plannedTargets[index] = target.target
	}
	derivativeRoot := filepath.Join(directory, "derivatives")
	if err := os.MkdirAll(derivativeRoot, 0o700); err != nil {
		report.Reason = "cohort temporary storage is unavailable"
		return report
	}
	transformer, err := newVIPSDerivativeTransformer(DerivativeOptions{
		VIPSCommand: options.VIPSCommand, VIPSHeaderCommand: cohortVIPSHeaderCommand(options.VIPSCommand),
		ICCProfile: options.ICCProfile, MaximumSourceBytes: cohortMaximumSourceBytes, MaximumOutputBytes: defaultDerivativeMaxBytes,
		TemporaryRoot: derivativeRoot,
	}, runner)
	if err != nil {
		report.Reason = "cohort derivative transformer is unavailable"
		return report
	}
	for iteration := 1; iteration <= iterations; iteration++ {
		file, err := os.Open(fixture.path)
		if err != nil {
			report.Reason = "cohort fixture could not be opened"
			return finalizeCohortSource(report, stageOrder, stageSamples)
		}
		source := DerivativeSource{Reader: file, Bytes: fixture.bytes, SHA256: fixture.sha256, Width: fixture.width, Height: fixture.height, Format: fixture.image}
		mark := runner.mark()
		started := time.Now()
		batch, beginErr := transformer.BeginBatch(ctx, source, plannedTargets)
		wall := time.Since(started).Milliseconds()
		_ = file.Close()
		measurement := runner.measurementsSince(mark)
		stageSamples["shared_source"] = append(stageSamples["shared_source"], CohortTimingSample{
			Iteration: iteration, WallMS: wall, ChildUserCPUMS: measurement.userMS, ChildSystemCPUMS: measurement.systemMS,
		})
		report.DecodeNormalizationCommandCount += cohortAutorotCalls(runner, mark)
		report.SampleCount++
		observeCohortTemporaryBytes(&report, derivativeRoot)
		if beginErr != nil {
			report.Reason = safeCohortDerivativeError(beginErr)
			return finalizeCohortSource(report, stageOrder, stageSamples)
		}
		report.SourceCopyCount++
		batchOK := true
		for _, target := range targets {
			mark = runner.mark()
			started = time.Now()
			output, transformErr := batch.Transform(ctx, target.target)
			var outputBytes int64
			if transformErr == nil {
				outputBytes, transformErr = consumeAndCloseCohortOutput(output.Reader)
			}
			wall = time.Since(started).Milliseconds()
			measurement = runner.measurementsSince(mark)
			stageSamples[target.name] = append(stageSamples[target.name], CohortTimingSample{
				Iteration: iteration, WallMS: wall, ChildUserCPUMS: measurement.userMS, ChildSystemCPUMS: measurement.systemMS,
			})
			observeCohortTemporaryBytes(&report, derivativeRoot)
			if transformErr != nil {
				report.Reason = safeCohortDerivativeError(transformErr)
				batchOK = false
				break
			}
			report.TargetCount++
			report.OutputBytes += outputBytes
		}
		if closeErr := batch.Close(); closeErr != nil && batchOK {
			report.Reason = "cohort derivative temporary cleanup failed"
			batchOK = false
		}
		observeCohortTemporaryBytes(&report, derivativeRoot)
		if !batchOK {
			return finalizeCohortSource(report, stageOrder, stageSamples)
		}
	}
	report.Status = "ok"
	return finalizeCohortSource(report, stageOrder, stageSamples)
}

func consumeAndCloseCohortOutput(reader io.ReadCloser) (int64, error) {
	if reader == nil {
		return 0, fmt.Errorf("cohort derivative output is unavailable")
	}
	bytes, copyErr := io.Copy(io.Discard, reader)
	closeErr := reader.Close()
	if copyErr != nil {
		return bytes, copyErr
	}
	return bytes, closeErr
}

func cohortAutorotCalls(runner *measuredCommandRunner, mark int) int {
	return runner.callsSince(mark, "autorot")
}

func observeCohortTemporaryBytes(report *CohortSourceReport, root string) {
	bytes, err := cohortDirectoryBytes(root)
	if err == nil && bytes > report.ObservedTemporaryHighWaterBytes {
		report.ObservedTemporaryHighWaterBytes = bytes
	}
}

func cohortDirectoryBytes(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("unexpected symbolic link")
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Size() < 0 || total > int64(^uint64(0)>>1)-info.Size() {
			return fmt.Errorf("temporary byte count is invalid")
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func safeCohortDerivativeError(err error) string {
	if errorsIsContext(err) {
		return "cohort qualification was cancelled"
	}
	_, message, _ := ClassifyDerivativeError(err)
	return message
}

func finalizeCohortSource(report CohortSourceReport, stageOrder []string, samples map[string][]CohortTimingSample) CohortSourceReport {
	report.Stages = make([]CohortStageReport, 0, len(stageOrder))
	for _, name := range stageOrder {
		stageSamples := samples[name]
		if stageSamples == nil {
			stageSamples = []CohortTimingSample{}
		}
		stage := CohortStageReport{Name: name, SampleCount: len(stageSamples), Samples: stageSamples}
		wallSamples := make([]int64, 0, len(stageSamples))
		for _, sample := range stageSamples {
			wallSamples = append(wallSamples, sample.WallMS)
			stage.ChildUserCPUMS += sample.ChildUserCPUMS
			stage.ChildSystemCPUMS += sample.ChildSystemCPUMS
		}
		stage.WallP50MS = nearestRankPercentile(wallSamples, 50)
		stage.WallP95MS = nearestRankPercentile(wallSamples, 95)
		report.ChildUserCPUMS += stage.ChildUserCPUMS
		report.ChildSystemCPUMS += stage.ChildSystemCPUMS
		report.Stages = append(report.Stages, stage)
	}
	return report
}

func nearestRankPercentile(samples []int64, percentile int) int64 {
	if len(samples) == 0 || percentile < 1 || percentile > 100 {
		return 0
	}
	ordered := append([]int64(nil), samples...)
	sort.Slice(ordered, func(left, right int) bool { return ordered[left] < ordered[right] })
	rank := (len(ordered)*percentile + 99) / 100
	return ordered[rank-1]
}

// WriteCohortText prints the cohort-only extension of the media doctor report.
// It is intentionally compact and contains no paths, hashes, EXIF, or command
// output.
func WriteCohortText(writer io.Writer, report CohortReport) error {
	if _, err := fmt.Fprintf(writer, "Cohort: %s (%s %s, %d iterations, %s %s)\n", report.Status, report.Evidence, report.Version, report.Iterations, report.Encoder.Name, report.Encoder.Version); err != nil {
		return err
	}
	for _, source := range report.Sources {
		if source.Status != "ok" {
			if _, err := fmt.Fprintf(writer, "cohort/%s: %s (%s)\n", source.Class, source.Status, source.Reason); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(writer, "cohort/%s: ok (%s, %dx%d, %d bytes, %d samples, %d targets, %d output bytes, temporary high-water %d bytes)\n", source.Class, source.Format, source.Width, source.Height, source.Bytes, source.SampleCount, source.TargetCount, source.OutputBytes, source.ObservedTemporaryHighWaterBytes); err != nil {
			return err
		}
		for _, stage := range source.Stages {
			if _, err := fmt.Fprintf(writer, "  %s: %d samples, p50 %d ms, p95 %d ms, child CPU %d/%d ms\n", stage.Name, stage.SampleCount, stage.WallP50MS, stage.WallP95MS, stage.ChildUserCPUMS, stage.ChildSystemCPUMS); err != nil {
				return err
			}
		}
	}
	return nil
}

var _ commandRunner = (*measuredCommandRunner)(nil)
