package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

const defaultDoctorTimeout = 5 * time.Minute
const maxDoctorCommandOutput = 64 * 1024
const maxLibRawCapabilitiesOutput = 1024

const expectedVIPSVersion = "vips-8.18.5"
const expectedLibRawVersion = "0.22.2"
const expectedVIPSHeaderVersion = expectedVIPSVersion

var safeVIPSVersion = regexp.MustCompile(`^vips-[0-9]+(\.[0-9]+)+$`)
var safeLibRawVersion = regexp.MustCompile(`^[0-9]+(\.[0-9]+)+$`)

const (
	DoctorSuiteQuick   = "quick"
	DoctorSuiteRelease = "release"
	DoctorSuiteCohort  = "cohort"
)

var codecProbes = []codecSpec{
	{
		Name: "jpeg-xl", Extension: ".jxl", SaveOperation: "jxlsave",
		SaveOptions:   []string{"--distance", "1", "--effort", "7", "--keep", "icc"},
		LoadOperation: "jxlload", SupportsAlpha: true,
	},
	{
		Name: "avif", Extension: ".avif", SaveOperation: "heifsave",
		SaveOptions:   []string{"--compression", "av1", "--Q", "75", "--bitdepth", "10", "--effort", "4", "--keep", "icc"},
		LoadOperation: "heifload", SupportsAlpha: true,
	},
	{
		Name: "jpeg", Extension: ".jpg", SaveOperation: "jpegsave",
		SaveOptions:   []string{"--Q", "88", "--keep", "icc"},
		LoadOperation: "jpegload",
	},
	{
		Name: "webp", Extension: ".webp", SaveOperation: "webpsave",
		SaveOptions:   []string{"--Q", "82", "--effort", "4", "--alpha-q", "100", "--keep", "icc"},
		LoadOperation: "webpload", SupportsAlpha: true,
	},
}

type codecSpec struct {
	Name          string
	Extension     string
	SaveOperation string
	SaveOptions   []string
	LoadOperation string
	SupportsAlpha bool
}

// DoctorOptions controls the bounded external libvips capability probe.
type DoctorOptions struct {
	VIPSCommand               string
	VIPSConcurrency           int
	LibRawCapabilitiesCommand string
	Timeout                   time.Duration
	Suite                     string
	ICCProfile                string
	CohortIterations          int
	CohortRawFixture          string
	CohortIncludeLightbox     bool
	CohortTargetProfile       string
}

// ToolProbe identifies the exact libvips executable exercised by the doctor.
type ToolProbe struct {
	Command string `json:"command"`
	Version string `json:"version,omitempty"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// LibRawProbe contains only fixed, runtime capability facts from the private
// LibRaw helper. It intentionally does not expose the helper path or any
// camera input metadata.
type LibRawProbe struct {
	Status              string `json:"status"`
	Version             string `json:"version,omitempty"`
	VersionNumber       int    `json:"version_number"`
	Capabilities        int    `json:"capabilities"`
	ZLIB                bool   `json:"zlib"`
	JPEG                bool   `json:"jpeg"`
	DNGSDK              bool   `json:"dngsdk"`
	RAWSPEED            bool   `json:"rawspeed"`
	X3FTOOLS            bool   `json:"x3ftools"`
	RAWEnabled          bool   `json:"raw_enabled"`
	DCRawLoadRegistered bool   `json:"dcrawload_registered"`
	// CompressedDNGSupported is the optional Adobe DNG SDK-backed specialty
	// capability reported by the helper. It is not a general DNG verdict and
	// is not required for RAW loader qualification or runtime activation.
	CompressedDNGSupported  bool   `json:"compressed_dng_supported"`
	RawDecodeQualified      bool   `json:"raw_decode_qualified"`
	CaptureMetadataContract string `json:"capture_metadata_contract,omitempty"`
	Message                 string `json:"message,omitempty"`
}

// CodecProbe records one real encode/decode round trip.
type CodecProbe struct {
	Name         string `json:"name"`
	Extension    string `json:"extension"`
	Status       string `json:"status"`
	EncodedBytes int64  `json:"encoded_bytes,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
	EncodeMS     int64  `json:"encode_ms,omitempty"`
	DecodeMS     int64  `json:"decode_ms,omitempty"`
	Message      string `json:"message,omitempty"`
}

// ColorProfileProbe identifies the exact bounded ICC fixture used by the
// release corpus without exposing a host path.
type ColorProfileProbe struct {
	Status  string `json:"status"`
	Source  string `json:"source,omitempty"`
	Bytes   int    `json:"bytes,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
	Message string `json:"message,omitempty"`
}

// CorpusProbe records one release-corpus behavior check.
type CorpusProbe struct {
	Name                string `json:"name"`
	Codec               string `json:"codec,omitempty"`
	Status              string `json:"status"`
	DurationMS          int64  `json:"duration_ms,omitempty"`
	EncodedBytes        int64  `json:"encoded_bytes,omitempty"`
	SHA256              string `json:"sha256,omitempty"`
	ProfileSHA256       string `json:"profile_sha256,omitempty"`
	OutputProfileSHA256 string `json:"output_profile_sha256,omitempty"`
	ProfileEquivalent   bool   `json:"profile_equivalent,omitempty"`
	MaxChannelDelta     *int   `json:"max_channel_delta,omitempty"`
	Width               int    `json:"width,omitempty"`
	Height              int    `json:"height,omitempty"`
	AlphaSamples        []int  `json:"alpha_samples,omitempty"`
	Rejected            bool   `json:"rejected,omitempty"`
	Outcome             string `json:"outcome,omitempty"`
	Message             string `json:"message,omitempty"`
}

// DoctorReport is safe to print as a diagnostic: it contains no input path or
// source media because the probe generates its own fixture in a temporary
// directory.
type DoctorReport struct {
	Status       string             `json:"status"`
	Suite        string             `json:"suite"`
	Corpus       string             `json:"corpus,omitempty"`
	CheckedAt    time.Time          `json:"checked_at"`
	DurationMS   int64              `json:"duration_ms"`
	Tool         ToolProbe          `json:"tool"`
	LibRaw       LibRawProbe        `json:"libraw"`
	ColorProfile *ColorProfileProbe `json:"color_profile,omitempty"`
	Codecs       []CodecProbe       `json:"codecs"`
	Checks       []CorpusProbe      `json:"checks,omitempty"`
	Cohort       *CohortReport      `json:"cohort,omitempty"`
}

// Healthy reports whether libvips and every release codec completed a real
// encode/decode round trip.
func (report DoctorReport) Healthy() bool {
	return report.Status == "ok"
}

type commandRunner interface {
	Run(context.Context, string, ...string) ([]byte, error)
}

type libRawCapabilitiesPayload struct {
	CaptureMetadataContract string `json:"capture_metadata_contract,omitempty"`
	Version                 string `json:"version"`
	VersionNumber           int    `json:"version_number"`
	Capabilities            int    `json:"capabilities"`
	ZLIB                    bool   `json:"zlib"`
	JPEG                    bool   `json:"jpeg"`
	DNGSDK                  bool   `json:"dngsdk"`
	RAWSPEED                bool   `json:"rawspeed"`
	X3FTOOLS                bool   `json:"x3ftools"`
}

type execCommandRunner struct{}

func (execCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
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
	started := time.Now()
	err := command.Run()
	observeNativeCommand(ctx, command, started, err)
	return output.Bytes(), err
}

// isolatedExecCommandRunner is deliberately private and fixed: setup-time
// media qualification must not inherit a root process's shell environment or
// working directory. It is not a caller-configurable process framework.
type isolatedExecCommandRunner struct{}

func (isolatedExecCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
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
	started := time.Now()
	err := command.Run()
	observeNativeCommand(ctx, command, started, err)
	return output.Bytes(), err
}

func observeNativeCommand(ctx context.Context, command *exec.Cmd, started time.Time, err error) {
	var userTime, systemTime time.Duration
	if state := command.ProcessState; state != nil {
		userTime = state.UserTime()
		systemTime = state.SystemTime()
	}
	observability.ObserveNative(ctx, time.Since(started), userTime, systemTime, err)
}

type boundedOutput struct {
	mu        sync.Mutex
	data      []byte
	limit     int
	truncated bool
}

func newBoundedOutput(limit int) *boundedOutput {
	return &boundedOutput{data: make([]byte, 0, min(limit, 1024)), limit: limit}
}

func (output *boundedOutput) Write(data []byte) (int, error) {
	output.mu.Lock()
	defer output.mu.Unlock()

	written := len(data)
	remaining := output.limit - len(output.data)
	if remaining <= 0 {
		output.truncated = output.truncated || written > 0
		return written, nil
	}
	if len(data) > remaining {
		output.data = append(output.data, data[:remaining]...)
		output.truncated = true
		return written, nil
	}
	output.data = append(output.data, data...)
	return written, nil
}

func (output *boundedOutput) Bytes() []byte {
	output.mu.Lock()
	defer output.mu.Unlock()

	result := append([]byte(nil), output.data...)
	if output.truncated {
		result = append(result, []byte("\n[command output truncated]")...)
	}
	return result
}

// ProbeCodecs runs the production libvips capability probe.
func ProbeCodecs(ctx context.Context, options DoctorOptions) DoctorReport {
	if strings.TrimSpace(options.Suite) == DoctorSuiteCohort {
		if reason := cohortTargetProfileProblem(options); reason != "" {
			return invalidCohortOptionsReport(options, time.Now, reason)
		}
	}
	if options.VIPSConcurrency == 0 {
		options.VIPSConcurrency = defaultVIPSConcurrency
	}
	command := strings.TrimSpace(options.VIPSCommand)
	if command == "" {
		command = "vips"
	}
	runner, err := bindVIPSConcurrency(execCommandRunner{}, command, options.VIPSConcurrency)
	if err != nil {
		return invalidVIPSConcurrencyReport(options, time.Now)
	}
	measured, _ := bindVIPSConcurrency(measuredExecCommandRunner{}, command, options.VIPSConcurrency)
	return probeCodecsWithCohortRunner(ctx, options, runner, newMeasuredCommandRunner(measured), time.Now)
}

// ProbeCodecsIsolated runs the same bounded codec probe through the fixed C
// locale, PATH, and working-directory child contract used by setup activation.
// The supplied command paths remain caller data for ordinary media tooling;
// setupapply independently derives only its sealed private wrapper paths.
func ProbeCodecsIsolated(ctx context.Context, options DoctorOptions) DoctorReport {
	if strings.TrimSpace(options.Suite) == DoctorSuiteCohort {
		if reason := cohortTargetProfileProblem(options); reason != "" {
			return invalidCohortOptionsReport(options, time.Now, reason)
		}
	}
	if options.VIPSConcurrency == 0 {
		options.VIPSConcurrency = defaultVIPSConcurrency
	}
	command := strings.TrimSpace(options.VIPSCommand)
	if command == "" {
		command = "vips"
	}
	base := isolatedExecCommandRunner{}
	runner, err := bindVIPSConcurrency(base, command, options.VIPSConcurrency)
	if err != nil {
		return invalidVIPSConcurrencyReport(options, time.Now)
	}
	return probeCodecsWithCohortRunner(ctx, options, runner, newMeasuredCommandRunner(runner), time.Now)
}

func invalidCohortOptionsReport(options DoctorOptions, now func() time.Time, reason string) DoctorReport {
	cohort := invalidCohortReport(options, reason)
	return DoctorReport{
		Status: "error", Suite: DoctorSuiteCohort, CheckedAt: now().UTC(),
		Tool:   ToolProbe{Command: "libvips", Status: "error", Message: "cohort options are invalid"},
		LibRaw: LibRawProbe{Status: "not_run", Message: "cohort qualification was not run"},
		Codecs: []CodecProbe{}, Cohort: &cohort,
	}
}

// VIPSHeaderHealthyIsolated verifies the exact private vipsheader wrapper
// used by the media worker. It accepts only an absolute carlina-vipsheader
// path, executes its fixed version, inspection, image-facts and JPEG crop/render
// contracts through the same isolated child contract as setup activation, and
// returns no process diagnostic.
func VIPSHeaderHealthyIsolated(ctx context.Context, command string) bool {
	if ctx == nil || ctx.Err() != nil || !filepath.IsAbs(command) || filepath.Clean(command) != command || filepath.Base(command) != "carlina-vipsheader" {
		return false
	}
	runner := isolatedExecCommandRunner{}
	output, err := runner.Run(ctx, command, "--version")
	if err != nil || ctx.Err() != nil {
		return false
	}
	version := strings.TrimSuffix(string(output), "\n")
	if strings.ContainsAny(version, "\r\n") || !safeVIPSVersion.MatchString(version) || version != expectedVIPSHeaderVersion {
		return false
	}
	contract, err := runner.Run(ctx, command, "--inspection-contract")
	if err != nil || ctx.Err() != nil || string(contract) != vipsInspectionHeaderContract+"\n" {
		return false
	}
	factsContract, err := runner.Run(ctx, command, "--image-facts-contract")
	if err != nil || ctx.Err() != nil || string(factsContract) != imageFactsContract+"\n" {
		return false
	}
	renderContract, err := runner.Run(ctx, command, "--jpeg-crop-render-contract")
	return err == nil && ctx.Err() == nil && string(renderContract) == jpegCropRenderContract+"\n"
}

func probeCodecs(
	ctx context.Context,
	options DoctorOptions,
	runner commandRunner,
	now func() time.Time,
) (report DoctorReport) {
	if strings.TrimSpace(options.Suite) == DoctorSuiteCohort {
		if reason := cohortTargetProfileProblem(options); reason != "" {
			return invalidCohortOptionsReport(options, now, reason)
		}
	}
	if options.VIPSConcurrency > 0 {
		command := strings.TrimSpace(options.VIPSCommand)
		if command == "" {
			command = "vips"
		}
		bound, err := bindVIPSConcurrency(runner, command, options.VIPSConcurrency)
		if err != nil {
			return invalidVIPSConcurrencyReport(options, now)
		}
		runner = bound
	}
	return probeCodecsWithCohortRunner(ctx, options, runner, newMeasuredCommandRunner(runner), now)
}

func invalidVIPSConcurrencyReport(options DoctorOptions, now func() time.Time) DoctorReport {
	return DoctorReport{
		Status: "error", Suite: strings.TrimSpace(options.Suite), CheckedAt: now().UTC(),
		Tool:   ToolProbe{Command: "libvips", Status: "error", Message: "libvips concurrency is outside the supported range"},
		LibRaw: LibRawProbe{Status: "not_run", Message: "libvips concurrency was not accepted"},
		Codecs: []CodecProbe{},
	}
}

func probeCodecsWithCohortRunner(
	ctx context.Context,
	options DoctorOptions,
	runner commandRunner,
	cohortRunner *measuredCommandRunner,
	now func() time.Time,
) (report DoctorReport) {
	started := time.Now()
	defer func() {
		report.DurationMS = time.Since(started).Milliseconds()
	}()

	command := strings.TrimSpace(options.VIPSCommand)
	if command == "" {
		command = "vips"
	}
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = defaultDoctorTimeout
	}
	suite := strings.TrimSpace(options.Suite)
	if suite == "" {
		suite = DoctorSuiteQuick
	}

	probeContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	toolCommand := command
	if suite == DoctorSuiteCohort {
		// Cohort reports must not reveal caller-selected executable paths, even
		// when the initial version probe fails.
		toolCommand = "libvips"
	}
	report = DoctorReport{
		Status:    "error",
		Suite:     suite,
		CheckedAt: now().UTC(),
		Tool:      ToolProbe{Command: toolCommand, Status: "error"},
		LibRaw:    LibRawProbe{Status: "not_run", Message: "libvips version was not accepted"},
		Codecs:    make([]CodecProbe, 0, len(codecProbes)),
	}
	if suite != DoctorSuiteQuick && suite != DoctorSuiteRelease && suite != DoctorSuiteCohort {
		report.Tool.Message = fmt.Sprintf("unsupported doctor suite %q", suite)
		return report
	}
	if suite == DoctorSuiteCohort {
		if reason := cohortTargetProfileProblem(options); reason != "" {
			report.Tool.Message = "cohort options are invalid"
			cohort := invalidCohortReport(options, reason)
			report.Cohort = &cohort
			return report
		}
	}

	versionOutput, err := runner.Run(probeContext, command, "--version")
	if err != nil {
		report.Tool.Message = boundedProbeError(probeContext, "libvips version probe failed")
		appendNotRunCodecs(&report, "libvips executable is unavailable")
		return report
	}

	version, err := parseVIPSVersion(versionOutput)
	if err != nil {
		report.Tool.Message = "libvips version output is invalid"
		appendNotRunCodecs(&report, "libvips version was not accepted")
		return report
	}
	report.Tool.Version = version
	if version != expectedVIPSVersion {
		report.Tool.Message = "libvips version must be " + expectedVIPSVersion
		appendNotRunCodecs(&report, "libvips version was not accepted")
		return report
	}
	report.Tool.Status = "ok"
	if suite == DoctorSuiteCohort {
		report.LibRaw = LibRawProbe{
			Status:  "not_run",
			Message: "cohort suite reports optional RAW qualification separately",
		}
		cohortDirectory, cohortErr := os.MkdirTemp("", "carlina-media-cohort-")
		if cohortErr != nil {
			report.Tool.Status = "error"
			report.Tool.Message = "create cohort directory failed"
			return report
		}
		defer os.RemoveAll(cohortDirectory)
		cohort := probeCohort(probeContext, options, cohortRunner, report.Tool.Version, cohortDirectory)
		report.Cohort = &cohort
		if cohort.Healthy() {
			report.Status = "ok"
		}
		return report
	}
	report.LibRaw = probeLibRaw(probeContext, runner, command, options.LibRawCapabilitiesCommand)
	if suite == DoctorSuiteRelease && report.LibRaw.CaptureMetadataContract != RawCaptureMetadataContract {
		report.LibRaw.Status = "error"
		report.LibRaw.Message = "LibRaw capture metadata contract is unavailable"
	}

	probeDirectory, err := os.MkdirTemp("", "carlina-media-doctor-")
	if err != nil {
		report.Tool.Status = "error"
		report.Tool.Message = "create probe directory failed"
		return report
	}
	defer os.RemoveAll(probeDirectory)

	inputPath := filepath.Join(probeDirectory, "input.png")
	if err := writeProbePNG(inputPath); err != nil {
		report.Tool.Status = "error"
		report.Tool.Message = "create probe image failed"
		return report
	}

	allHealthy := report.LibRaw.Status == "ok"
	for _, codec := range codecProbes {
		result := probeCodec(probeContext, runner, command, probeDirectory, inputPath, codec, 16, 12, "small")
		if result.Status != "ok" {
			allHealthy = false
		}
		report.Codecs = append(report.Codecs, result)
	}
	if suite == DoctorSuiteRelease {
		report.Corpus = releaseCorpusVersion
		profilePath, profile := resolveICCProfile(options.ICCProfile)
		report.ColorProfile = &profile
		if profile.Status != "ok" {
			allHealthy = false
		}
		report.Checks = probeReleaseCorpus(
			probeContext,
			runner,
			command,
			probeDirectory,
			inputPath,
			profilePath,
			profile,
		)
		for _, check := range report.Checks {
			if check.Status != "ok" {
				allHealthy = false
			}
		}
	}
	if allHealthy {
		report.Status = "ok"
	}
	return report
}

func appendNotRunCodecs(report *DoctorReport, message string) {
	for _, codec := range codecProbes {
		report.Codecs = append(report.Codecs, CodecProbe{
			Name:      codec.Name,
			Extension: codec.Extension,
			Status:    "not_run",
			Message:   message,
		})
	}
}

func probeLibRaw(
	ctx context.Context,
	runner commandRunner,
	vipsCommand string,
	configuredHelperCommand string,
) LibRawProbe {
	probe := LibRawProbe{Status: "error"}
	issues := make([]string, 0, 3)

	configOutput, err := runner.Run(ctx, vipsCommand, "--vips-config")
	if err != nil {
		issues = append(issues, boundedProbeError(ctx, "vips RAW configuration probe failed"))
	} else if probe.RAWEnabled = rawConfigEnabled(configOutput); !probe.RAWEnabled {
		issues = append(issues, "vips RAW/libraw_r support is not enabled")
	}

	foreignOutput, err := runner.Run(ctx, vipsCommand, "-l", "foreign")
	if err != nil {
		issues = append(issues, boundedProbeError(ctx, "vips foreign-loader probe failed"))
	} else if probe.DCRawLoadRegistered = dcrawLoadRegistered(foreignOutput); !probe.DCRawLoadRegistered {
		issues = append(issues, "vips dcrawload loader is not registered")
	}

	helperCommand, ok := libRawCapabilitiesCommand(vipsCommand, configuredHelperCommand)
	if !ok {
		issues = append(issues, "LibRaw capabilities command must be explicit unless --vips-command names carlina-vips")
	} else {
		helperOutput, helperErr := runner.Run(ctx, helperCommand)
		if helperErr != nil {
			issues = append(issues, boundedProbeError(ctx, "LibRaw capabilities helper failed"))
		} else {
			payload, parseErr := parseLibRawCapabilities(helperOutput)
			if parseErr != nil {
				issues = append(issues, "LibRaw capabilities helper output is invalid")
			} else {
				probe.CaptureMetadataContract = payload.CaptureMetadataContract
				probe.Version = payload.Version
				probe.VersionNumber = payload.VersionNumber
				probe.Capabilities = payload.Capabilities
				probe.ZLIB = payload.ZLIB
				probe.JPEG = payload.JPEG
				probe.DNGSDK = payload.DNGSDK
				probe.RAWSPEED = payload.RAWSPEED
				probe.X3FTOOLS = payload.X3FTOOLS
				probe.CompressedDNGSupported = payload.DNGSDK
			}
		}
	}

	if len(issues) == 0 {
		probe.Status = "ok"
		return probe
	}
	probe.Message = strings.Join(issues, "; ")
	return probe
}

func libRawCapabilitiesCommand(vipsCommand string, configuredCommand string) (string, bool) {
	configuredCommand = strings.TrimSpace(configuredCommand)
	if configuredCommand != "" {
		return configuredCommand, true
	}
	vipsCommand = strings.TrimSpace(vipsCommand)
	if filepath.Base(filepath.Clean(vipsCommand)) != "carlina-vips" {
		return "", false
	}
	return filepath.Join(filepath.Dir(vipsCommand), "carlina-libraw-capabilities"), true
}

func rawConfigEnabled(output []byte) bool {
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		if !strings.Contains(line, "raw") || !strings.Contains(line, "libraw_r") {
			continue
		}
		if strings.Contains(line, "false") || strings.Contains(line, "disabled") || strings.Contains(line, "not enabled") {
			continue
		}
		if strings.Contains(line, "true") || strings.Contains(line, "yes") || strings.Contains(line, "enabled") {
			return true
		}
	}
	return false
}

func dcrawLoadRegistered(output []byte) bool {
	return bytes.Contains(output, []byte("dcrawload")) || bytes.Contains(output, []byte("VipsForeignLoadDcRaw"))
}

func boundedProbeError(ctx context.Context, fallback string) string {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr.Error()
	}
	return fallback
}

func parseVIPSVersion(output []byte) (string, error) {
	version := strings.TrimSuffix(string(output), "\n")
	if strings.ContainsAny(version, "\r\n") || !safeVIPSVersion.MatchString(version) {
		return "", fmt.Errorf("invalid libvips version output")
	}
	return version, nil
}

func parseLibRawCapabilities(output []byte) (libRawCapabilitiesPayload, error) {
	var payload libRawCapabilitiesPayload
	if len(output) == 0 || len(output) > maxLibRawCapabilitiesOutput {
		return payload, fmt.Errorf("LibRaw capability payload exceeds bounds")
	}
	if output[len(output)-1] == '\n' {
		output = output[:len(output)-1]
	}
	if len(output) == 0 || output[0] != '{' || output[len(output)-1] != '}' || bytes.ContainsAny(output, "\r\n") {
		return payload, fmt.Errorf("LibRaw capability payload is not one JSON line")
	}

	decoder := json.NewDecoder(bytes.NewReader(output))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return payload, fmt.Errorf("LibRaw capability payload is not an object")
	}
	required := map[string]bool{
		"version": false, "version_number": false, "capabilities": false,
		"zlib": false, "jpeg": false, "dngsdk": false, "rawspeed": false, "x3ftools": false,
	}
	optionalContractPresent := false
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return payload, fmt.Errorf("LibRaw capability payload has an invalid field")
		}
		name, ok := token.(string)
		if !ok {
			return payload, fmt.Errorf("LibRaw capability payload has an invalid field name")
		}
		if _, known := required[name]; (!known && name != "capture_metadata_contract") || required[name] || (name == "capture_metadata_contract" && optionalContractPresent) {
			return payload, fmt.Errorf("LibRaw capability payload has an unknown or duplicate field")
		}
		if name == "capture_metadata_contract" {
			optionalContractPresent = true
		} else {
			required[name] = true
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return payload, fmt.Errorf("LibRaw capability payload has an invalid value")
		}
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim('}') {
		return payload, fmt.Errorf("LibRaw capability payload is incomplete")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return payload, fmt.Errorf("LibRaw capability payload has trailing data")
	}
	for name, present := range required {
		if !present {
			return payload, fmt.Errorf("LibRaw capability payload is missing %s", name)
		}
	}
	if err := json.Unmarshal(output, &payload); err != nil {
		return libRawCapabilitiesPayload{}, fmt.Errorf("LibRaw capability payload has invalid types")
	}
	if optionalContractPresent && payload.CaptureMetadataContract != RawCaptureMetadataContract {
		return libRawCapabilitiesPayload{}, fmt.Errorf("LibRaw capability payload has an unsupported capture contract")
	}
	if !safeLibRawVersion.MatchString(payload.Version) || payload.Version != expectedLibRawVersion ||
		payload.VersionNumber < 0 || payload.Capabilities < 0 {
		return libRawCapabilitiesPayload{}, fmt.Errorf("LibRaw capability payload has unsafe values")
	}
	return payload, nil
}

func probeCodec(
	ctx context.Context,
	runner commandRunner,
	command string,
	probeDirectory string,
	inputPath string,
	codec codecSpec,
	expectedWidth int,
	expectedHeight int,
	prefix string,
) CodecProbe {
	result := CodecProbe{Name: codec.Name, Extension: codec.Extension, Status: "error"}
	encodedPath := filepath.Join(probeDirectory, prefix+"-encoded"+codec.Extension)
	decodedPath := filepath.Join(probeDirectory, prefix+"-decoded-"+codec.Name+".png")

	encodeStarted := time.Now()
	encodeArguments := []string{codec.SaveOperation, inputPath, encodedPath}
	encodeArguments = append(encodeArguments, codec.SaveOptions...)
	output, err := runner.Run(ctx, command, encodeArguments...)
	result.EncodeMS = time.Since(encodeStarted).Milliseconds()
	if err != nil {
		result.Message = "encode: " + commandError(ctx, err, output, probeDirectory)
		return result
	}

	encoded, err := os.ReadFile(encodedPath)
	if err != nil {
		result.Message = "read encoded output failed"
		return result
	}
	if err := validateSignature(codec.Name, encoded); err != nil {
		result.Message = err.Error()
		return result
	}
	result.EncodedBytes = int64(len(encoded))
	hash := sha256.Sum256(encoded)
	result.SHA256 = hex.EncodeToString(hash[:])

	decodeStarted := time.Now()
	output, err = runner.Run(ctx, command,
		codec.LoadOperation, encodedPath, decodedPath, "--fail-on", "truncated")
	result.DecodeMS = time.Since(decodeStarted).Milliseconds()
	if err != nil {
		result.Message = "decode: " + commandError(ctx, err, output, probeDirectory)
		return result
	}

	decoded, err := os.Open(decodedPath)
	if err != nil {
		result.Message = "open decoded output failed"
		return result
	}
	config, err := png.DecodeConfig(decoded)
	closeErr := decoded.Close()
	if err != nil {
		result.Message = fmt.Sprintf("decode generated PNG: %v", err)
		return result
	}
	if closeErr != nil {
		result.Message = fmt.Sprintf("close generated PNG: %v", closeErr)
		return result
	}
	if config.Width != expectedWidth || config.Height != expectedHeight {
		result.Message = fmt.Sprintf("decoded dimensions are %dx%d, want %dx%d",
			config.Width, config.Height, expectedWidth, expectedHeight)
		return result
	}

	result.Status = "ok"
	result.Width = config.Width
	result.Height = config.Height
	return result
}

func writeProbePNG(path string) error {
	imageData := image.NewNRGBA(image.Rect(0, 0, 16, 12))
	for y := 0; y < imageData.Bounds().Dy(); y++ {
		for x := 0; x < imageData.Bounds().Dx(); x++ {
			imageData.SetNRGBA(x, y, color.NRGBA{
				R: uint8(x * 15),
				G: uint8(y * 20),
				B: uint8((x*11 + y*7) % 256),
				A: 255,
			})
		}
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	encodeErr := png.Encode(file, imageData)
	closeErr := file.Close()
	if encodeErr != nil {
		return encodeErr
	}
	return closeErr
}

func validateSignature(codec string, data []byte) error {
	valid := false
	switch codec {
	case "jpeg-xl":
		codestream := len(data) >= 2 && data[0] == 0xff && data[1] == 0x0a
		container := len(data) >= 12 && bytes.Equal(data[:12], []byte{0, 0, 0, 12, 'J', 'X', 'L', ' ', 13, 10, 0x87, 10})
		valid = codestream || container
	case "avif":
		valid = hasISOBaseMediaBrand(data, "avif", "avis")
	case "jpeg":
		valid = len(data) >= 2 && data[0] == 0xff && data[1] == 0xd8
	case "webp":
		valid = len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP"))
	}
	if !valid {
		return fmt.Errorf("encoded output does not have a valid %s signature", codec)
	}
	return nil
}

func hasISOBaseMediaBrand(data []byte, accepted ...string) bool {
	if len(data) < 16 || !bytes.Equal(data[4:8], []byte("ftyp")) {
		return false
	}
	boxSize := int(binary.BigEndian.Uint32(data[:4]))
	if boxSize < 16 || boxSize > len(data) {
		return false
	}
	for _, brand := range accepted {
		if len(brand) == 4 && bytes.Equal(data[8:12], []byte(brand)) {
			return true
		}
	}
	for offset := 16; offset+4 <= boxSize; offset += 4 {
		for _, brand := range accepted {
			if len(brand) == 4 && bytes.Equal(data[offset:offset+4], []byte(brand)) {
				return true
			}
		}
	}
	return false
}

func commandError(ctx context.Context, err error, output []byte, probeDirectory string) string {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr.Error()
	}
	message := strings.TrimSpace(string(output))
	if probeDirectory != "" {
		message = strings.ReplaceAll(message, probeDirectory, "<probe-directory>")
	}
	if message == "" {
		return err.Error()
	}
	return fmt.Sprintf("%v: %s", err, message)
}

// WriteDoctorText prints a compact human-readable report.
func WriteDoctorText(writer io.Writer, report DoctorReport) error {
	if _, err := fmt.Fprintf(writer, "Media doctor: %s (suite %s, %d ms)\n",
		report.Status, report.Suite, report.DurationMS); err != nil {
		return err
	}
	if report.Tool.Version != "" {
		if _, err := fmt.Fprintf(writer, "libvips: %s (%s)\n", report.Tool.Status, report.Tool.Version); err != nil {
			return err
		}
	} else if _, err := fmt.Fprintf(writer, "libvips: %s (%s)\n", report.Tool.Status, report.Tool.Message); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(writer,
		"LibRaw: %s (version %s, version number %d, capabilities %d, zlib=%t, jpeg=%t, dngsdk=%t, rawspeed=%t, x3ftools=%t, raw enabled=%t, dcrawload=%t, DNGSDK-backed compressed DNG=%t, real camera decode qualified=%t)\n",
		report.LibRaw.Status,
		report.LibRaw.Version,
		report.LibRaw.VersionNumber,
		report.LibRaw.Capabilities,
		report.LibRaw.ZLIB,
		report.LibRaw.JPEG,
		report.LibRaw.DNGSDK,
		report.LibRaw.RAWSPEED,
		report.LibRaw.X3FTOOLS,
		report.LibRaw.RAWEnabled,
		report.LibRaw.DCRawLoadRegistered,
		report.LibRaw.CompressedDNGSupported,
		report.LibRaw.RawDecodeQualified,
	); err != nil {
		return err
	}
	if report.LibRaw.Message != "" {
		if _, err := fmt.Fprintf(writer, "LibRaw detail: %s\n", report.LibRaw.Message); err != nil {
			return err
		}
	}
	if report.ColorProfile != nil {
		if report.ColorProfile.Status == "ok" {
			if _, err := fmt.Fprintf(writer, "ICC profile: ok (%s, %d bytes, sha256 %s)\n",
				report.ColorProfile.Source, report.ColorProfile.Bytes, report.ColorProfile.SHA256); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(writer, "ICC profile: %s (%s)\n",
			report.ColorProfile.Status, report.ColorProfile.Message); err != nil {
			return err
		}
	}
	for _, codec := range report.Codecs {
		if codec.Status == "ok" {
			if _, err := fmt.Fprintf(writer, "%s: ok (%dx%d, %d bytes, encode %d ms, decode %d ms, sha256 %s)\n",
				codec.Name, codec.Width, codec.Height, codec.EncodedBytes,
				codec.EncodeMS, codec.DecodeMS, codec.SHA256); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(writer, "%s: %s (%s)\n", codec.Name, codec.Status, codec.Message); err != nil {
			return err
		}
	}
	for _, check := range report.Checks {
		label := check.Name
		if check.Codec != "" {
			label += "/" + check.Codec
		}
		if check.Status == "ok" {
			detail := fmt.Sprintf("%d ms", check.DurationMS)
			if check.Outcome != "" {
				detail += ", " + check.Outcome
			}
			if check.ProfileEquivalent {
				detail += ", ICC equivalent"
				if check.MaxChannelDelta != nil {
					detail += fmt.Sprintf(" (max channel delta %d)", *check.MaxChannelDelta)
				}
			}
			if _, err := fmt.Fprintf(writer, "%s: ok (%s)\n", label, detail); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(writer, "%s: %s (%s)\n", label, check.Status, check.Message); err != nil {
			return err
		}
	}
	if report.Cohort != nil {
		if err := WriteCohortText(writer, *report.Cohort); err != nil {
			return err
		}
	}
	return nil
}
