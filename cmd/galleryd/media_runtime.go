package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
)

const (
	defaultMediaRuntimeTimeout = 5 * time.Minute
	maximumMediaRuntimeTimeout = 30 * time.Minute

	mediaRuntimeStageRequestID    = "galleryd-media-runtime-stage-v1"
	mediaRuntimeValidateRequestID = "galleryd-media-runtime-validate-v1"
	mediaRuntimeActivateRequestID = "galleryd-media-runtime-activate-v1"
)

var errMediaRuntimeValidationFailed = errors.New("media runtime validation failed")

// mediaRuntimeRepository is deliberately kept at the command boundary. It
// allows the command tests to use an in-memory fake without running a doctor
// or opening PostgreSQL, while the production constructor remains the one
// database-backed authority in internal/mediaruntime.
type mediaRuntimeRepository interface {
	StageProfile(context.Context, mediaruntime.Actor, mediaruntime.ProfileInput) (mediaruntime.Profile, error)
	ProfileForValidation(context.Context, mediaruntime.Actor, string) (mediaruntime.Profile, error)
	RecordValidation(context.Context, mediaruntime.Actor, mediaruntime.ValidationInput) (mediaruntime.Validation, error)
	Activate(context.Context, mediaruntime.Actor, mediaruntime.ActivateInput) (mediaruntime.Snapshot, error)
	Status(context.Context) (mediaruntime.Status, error)
}

var newMediaRuntimeRepository = func(pool *pgxpool.Pool) (mediaRuntimeRepository, error) {
	return mediaruntime.NewRepository(pool)
}

var probeMediaRuntime = func(ctx context.Context, options media.DoctorOptions) media.DoctorReport {
	return media.ProbeCodecsIsolated(ctx, options)
}

func runMediaRuntime(args []string, stdout io.Writer, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("media-runtime requires a target; supported targets: stage, validate, activate, status")
	}
	switch args[0] {
	case "stage":
		return runMediaRuntimeStage(args[1:], stdout, stderr)
	case "validate":
		return runMediaRuntimeValidate(args[1:], stdout, stderr)
	case "activate":
		return runMediaRuntimeActivate(args[1:], stdout, stderr)
	case "status":
		return runMediaRuntimeStatus(args[1:], stdout, stderr)
	default:
		return errors.New("unsupported media-runtime target; supported targets: stage, validate, activate, status")
	}
}

func runMediaRuntimeStage(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd media-runtime stage", flag.ContinueOnError)
	flags.SetOutput(stderr)
	actorUserID := flags.String("actor-user-id", "", "administrator user UUID recorded in the audit event")
	maximumInspectionSourceBytes := flags.Int64("maximum-inspection-source-bytes", mediaruntime.DefaultMaximumInspectionSourceBytes, "maximum source bytes admitted to media inspection")
	maximumSourcePixels := flags.Int64("maximum-source-pixels", mediaruntime.DefaultMaximumSourcePixels, "maximum decoded source pixels")
	maximumSourceDimension := flags.Int("maximum-source-dimension", mediaruntime.DefaultMaximumSourceDimension, "maximum source width or height")
	maximumDerivativeBytes := flags.Int64("maximum-derivative-bytes", mediaruntime.DefaultMaximumDerivativeBytes, "maximum generated derivative bytes")
	maximumDecodeBytes := flags.Int64("maximum-decode-bytes", mediaruntime.DefaultMaximumDecodeBytes, "maximum shared decode bytes")
	maximumActiveMediaJobs := flags.Int("maximum-active-media-jobs", mediaruntime.DefaultMaximumActiveMediaJobs, "maximum concurrently active media jobs")
	maximumNativeThreadsPerJob := flags.Int("maximum-native-threads-per-job", mediaruntime.DefaultMaximumNativeThreadsPerJob, "maximum libvips native threads used by each active media job")
	timeout := flags.Duration("timeout", defaultMediaRuntimeTimeout, "bounded stage timeout")
	jsonOutput := flags.Bool("json", false, "write the safe result as JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected stage argument")
	}
	if !validCLIActorID(*actorUserID) {
		return errors.New("--actor-user-id must be an administrator UUID")
	}
	limits := mediaruntime.Limits{
		MaximumInspectionSourceBytes: *maximumInspectionSourceBytes,
		MaximumSourcePixels:          *maximumSourcePixels,
		MaximumSourceDimension:       *maximumSourceDimension,
		MaximumDerivativeBytes:       *maximumDerivativeBytes,
		MaximumDecodeBytes:           *maximumDecodeBytes,
		MaximumActiveMediaJobs:       *maximumActiveMediaJobs,
		MaximumNativeThreadsPerJob:   *maximumNativeThreadsPerJob,
	}
	if err := validateMediaRuntimeLimits(limits); err != nil {
		return err
	}
	if err := validateMediaRuntimeTimeout(*timeout); err != nil {
		return err
	}

	ctx, stop := mediaRuntimeSignalContext(*timeout)
	defer stop()
	repository, closeRepository, err := openMediaRuntimeRepository(ctx)
	if err != nil {
		return err
	}
	defer closeRepository()
	profile, err := repository.StageProfile(ctx, mediaruntime.Actor{
		UserID: strings.TrimSpace(*actorUserID), RequestID: mediaRuntimeStageRequestID,
	}, mediaruntime.ProfileInput{
		MediaStackIdentity: runtimecontract.MediaStackIdentity,
		Limits:             limits,
	})
	if err != nil {
		return err
	}
	projection := projectMediaRuntimeStage(profile)
	if *jsonOutput {
		return writeJSON(stdout, projection)
	}
	_, err = fmt.Fprintf(stdout, "Staged media runtime profile %s (version %d)\n", projection.ProfileID, projection.ProfileVersion)
	return err
}

func runMediaRuntimeValidate(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd media-runtime validate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	actorUserID := flags.String("actor-user-id", "", "administrator user UUID recorded in the audit event")
	profileID := flags.String("profile-id", "", "immutable staged media runtime profile UUID")
	vipsCommand := flags.String("vips-command", "vips", "libvips command path")
	vipsHeaderCommand := flags.String("vipsheader-command", "", "qualified header command path; defaults beside the libvips launcher")
	libRawCapabilitiesCommand := flags.String("libraw-capabilities-command", "", "private LibRaw capabilities command path")
	iccProfile := flags.String("icc-profile", "", "bounded sRGB ICC profile path")
	timeout := flags.Duration("timeout", defaultMediaRuntimeTimeout, "bounded release-suite timeout")
	jsonOutput := flags.Bool("json", false, "write the safe result as JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected validate argument")
	}
	if !validCLIActorID(*actorUserID) {
		return errors.New("--actor-user-id must be an administrator UUID")
	}
	if !validCLIRevisionID(*profileID) {
		return errors.New("--profile-id must be a media runtime profile UUID")
	}
	if strings.TrimSpace(*vipsCommand) == "" {
		return errors.New("--vips-command must not be empty")
	}
	if err := validateMediaRuntimeTimeout(*timeout); err != nil {
		return err
	}

	ctx, stop := mediaRuntimeSignalContext(*timeout)
	defer stop()
	repository, closeRepository, err := openMediaRuntimeRepository(ctx)
	if err != nil {
		return err
	}
	defer closeRepository()
	actor := mediaruntime.Actor{UserID: strings.TrimSpace(*actorUserID), RequestID: mediaRuntimeValidateRequestID}
	profile, err := repository.ProfileForValidation(ctx, actor, strings.TrimSpace(*profileID))
	if err != nil {
		return err
	}
	input := normalizeMediaRuntimeValidation(strings.TrimSpace(*profileID), media.DoctorReport{}, "")
	commands, resolved := resolveMediaRuntimeCommands(normalizeMediaWorkerCommands(*vipsCommand, *vipsHeaderCommand, *libRawCapabilitiesCommand, *iccProfile))
	if resolved {
		input = probeMediaRuntimeValidation(ctx, strings.TrimSpace(*profileID), commands, media.DoctorOptions{
			VIPSConcurrency: profile.Limits.MaximumNativeThreadsPerJob,
			Suite:           media.DoctorSuiteRelease, Timeout: *timeout,
		}, nativeMediaRuntimeChecks())
	}
	validation, operationErr := repository.RecordValidation(ctx, actor, input)
	operationErr = mediaRuntimeValidationOperationError(input.Status, operationErr)
	if operationErr != nil && validation.ValidationID == 0 {
		return operationErr
	}
	projection := projectMediaRuntimeValidation(validation)
	if *jsonOutput {
		if err := writeJSON(stdout, projection); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(stdout, "Media runtime validation %d for profile %s: %s\n", projection.ValidationID, projection.ProfileID, projection.Status); err != nil {
			return err
		}
	}
	if operationErr != nil {
		return operationErr
	}
	return nil
}

func runMediaRuntimeActivate(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd media-runtime activate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	actorUserID := flags.String("actor-user-id", "", "administrator user UUID recorded in the audit event")
	profileID := flags.String("profile-id", "", "validated media runtime profile UUID")
	validationID := flags.Int64("validation-id", 0, "successful release validation identity")
	expectedGeneration := flags.Int64("expected-generation", -1, "current media runtime activation generation")
	reason := flags.String("reason", "", "optional bounded operator reason")
	timeout := flags.Duration("timeout", defaultMediaRuntimeTimeout, "bounded activation timeout")
	jsonOutput := flags.Bool("json", false, "write the safe result as JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected activate argument")
	}
	if !validCLIActorID(*actorUserID) {
		return errors.New("--actor-user-id must be an administrator UUID")
	}
	if !validCLIRevisionID(*profileID) {
		return errors.New("--profile-id must be a media runtime profile UUID")
	}
	if *validationID < 1 {
		return errors.New("--validation-id must be positive")
	}
	if *expectedGeneration < 0 {
		return errors.New("--expected-generation must be zero or greater")
	}
	if err := validateCLIActivationReason(*reason); err != nil {
		return err
	}
	if err := validateMediaRuntimeTimeout(*timeout); err != nil {
		return err
	}

	ctx, stop := mediaRuntimeSignalContext(*timeout)
	defer stop()
	repository, closeRepository, err := openMediaRuntimeRepository(ctx)
	if err != nil {
		return err
	}
	defer closeRepository()
	snapshot, err := repository.Activate(ctx, mediaruntime.Actor{
		UserID: strings.TrimSpace(*actorUserID), RequestID: mediaRuntimeActivateRequestID,
	}, mediaruntime.ActivateInput{
		ExpectedGeneration: *expectedGeneration,
		ProfileID:          strings.TrimSpace(*profileID),
		ValidationID:       *validationID,
		Reason:             strings.TrimSpace(*reason),
	})
	if err != nil {
		return err
	}
	projection := projectMediaRuntimeActivation(snapshot)
	if *jsonOutput {
		return writeJSON(stdout, projection)
	}
	if _, err := fmt.Fprintf(stdout, "Activated media runtime generation %d\n", projection.ActivationGeneration); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "Media workers must be restarted to adopt the activated generation.")
	return err
}

func runMediaRuntimeStatus(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd media-runtime status", flag.ContinueOnError)
	flags.SetOutput(stderr)
	timeout := flags.Duration("timeout", 15*time.Second, "bounded status timeout")
	jsonOutput := flags.Bool("json", false, "write the safe result as JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected status argument")
	}
	if err := validateMediaRuntimeTimeout(*timeout); err != nil {
		return err
	}

	ctx, stop := mediaRuntimeSignalContext(*timeout)
	defer stop()
	repository, closeRepository, err := openMediaRuntimeRepository(ctx)
	if err != nil {
		return err
	}
	defer closeRepository()
	status, err := repository.Status(ctx)
	if err != nil {
		return err
	}
	projection := projectMediaRuntimeStatus(status)
	if *jsonOutput {
		return writeJSON(stdout, projection)
	}
	if projection.State == "inactive" {
		_, err := fmt.Fprintln(stdout, "Media runtime: inactive")
		return err
	}
	_, err = fmt.Fprintf(stdout, "Media runtime: active generation %d (worker restart required: %t)\n", projection.ActivationGeneration, projection.RestartRequired)
	return err
}

func openMediaRuntimeRepository(ctx context.Context) (mediaRuntimeRepository, func(), error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, func() {}, err
	}
	pool, err := database.Open(ctx, cfg.DatabaseURL, database.PoolSettings{
		MaxConnections: cfg.DatabaseMaxConns,
		MinConnections: 0,
		ConnectTimeout: cfg.DatabaseConnect,
	})
	if err != nil {
		return nil, func() {}, err
	}
	closePool := func() { pool.Close() }
	if err := database.RequireCurrent(ctx, pool); err != nil {
		closePool()
		return nil, func() {}, err
	}
	repository, err := newMediaRuntimeRepository(pool)
	if err != nil {
		closePool()
		return nil, func() {}, err
	}
	return repository, closePool, nil
}

type mediaRuntimeStageProjection struct {
	ProfileID      string                `json:"profile_id"`
	ProfileVersion int                   `json:"profile_version"`
	Limits         mediaRuntimeLimitsDTO `json:"limits"`
}

type mediaRuntimeValidationProjection struct {
	ValidationID       int64                       `json:"validation_id"`
	ProfileID          string                      `json:"profile_id"`
	Status             string                      `json:"status"`
	ValidationContract string                      `json:"validation_contract"`
	Capabilities       mediaRuntimeCapabilitiesDTO `json:"capabilities"`
}

type mediaRuntimeActivationProjection struct {
	ActivationGeneration int64                       `json:"activation_generation"`
	Limits               mediaRuntimeLimitsDTO       `json:"limits"`
	ValidationContract   string                      `json:"validation_contract"`
	Capabilities         mediaRuntimeCapabilitiesDTO `json:"capabilities"`
	RestartRequired      bool                        `json:"restart_required"`
}

type mediaRuntimeStatusProjection struct {
	State                string                       `json:"state"`
	ActivationGeneration int64                        `json:"activation_generation,omitempty"`
	ValidationContract   string                       `json:"validation_contract,omitempty"`
	Limits               *mediaRuntimeLimitsDTO       `json:"limits,omitempty"`
	Capabilities         *mediaRuntimeCapabilitiesDTO `json:"capabilities,omitempty"`
	RestartRequired      bool                         `json:"restart_required"`
}

type mediaRuntimeLimitsDTO struct {
	MaximumInspectionSourceBytes int64 `json:"maximum_inspection_source_bytes"`
	MaximumSourcePixels          int64 `json:"maximum_source_pixels"`
	MaximumSourceDimension       int   `json:"maximum_source_dimension"`
	MaximumDerivativeBytes       int64 `json:"maximum_derivative_bytes"`
	MaximumDecodeBytes           int64 `json:"maximum_decode_bytes"`
	MaximumActiveMediaJobs       int   `json:"maximum_active_media_jobs"`
	MaximumNativeThreadsPerJob   int   `json:"maximum_native_threads_per_job"`
}

type mediaRuntimeCapabilitiesDTO struct {
	ReleaseSuiteSuccess bool `json:"release_suite_success"`
	JPEGQualified       bool `json:"jpeg_qualified"`
	WebPQualified       bool `json:"webp_qualified"`
	AVIFQualified       bool `json:"avif_qualified"`
	JPEGXLQualified     bool `json:"jpeg_xl_qualified"`
	ICCQualified        bool `json:"icc_qualified"`
	RAWQualified        bool `json:"raw_qualified"`
}

func projectMediaRuntimeStage(profile mediaruntime.Profile) mediaRuntimeStageProjection {
	return mediaRuntimeStageProjection{
		ProfileID: profile.ProfileID, ProfileVersion: profile.ProfileVersion,
		Limits: projectMediaRuntimeLimits(profile.Limits),
	}
}

func projectMediaRuntimeValidation(validation mediaruntime.Validation) mediaRuntimeValidationProjection {
	return mediaRuntimeValidationProjection{
		ValidationID: validation.ValidationID, ProfileID: validation.ProfileID,
		Status: validation.Status, ValidationContract: validation.ValidationContract,
		Capabilities: projectMediaRuntimeCapabilities(validation.Facts),
	}
}

func projectMediaRuntimeActivation(snapshot mediaruntime.Snapshot) mediaRuntimeActivationProjection {
	return mediaRuntimeActivationProjection{
		ActivationGeneration: snapshot.ActivationGeneration,
		Limits:               projectMediaRuntimeLimits(snapshot.Profile.Limits),
		ValidationContract:   snapshot.ValidationContract,
		Capabilities:         projectMediaRuntimeCapabilities(snapshot.Facts),
		RestartRequired:      true,
	}
}

func projectMediaRuntimeStatus(status mediaruntime.Status) mediaRuntimeStatusProjection {
	projection := mediaRuntimeStatusProjection{State: status.State, RestartRequired: status.RestartRequired}
	if status.State == "active" && status.Limits != nil && status.Capabilities != nil {
		projection.ActivationGeneration = status.ActivationGeneration
		projection.ValidationContract = status.ValidationContract
		limits := projectMediaRuntimeLimits(*status.Limits)
		capabilities := projectMediaRuntimeCapabilities(*status.Capabilities)
		projection.Limits = &limits
		projection.Capabilities = &capabilities
	}
	return projection
}

func projectMediaRuntimeLimits(limits mediaruntime.Limits) mediaRuntimeLimitsDTO {
	return mediaRuntimeLimitsDTO{
		MaximumInspectionSourceBytes: limits.MaximumInspectionSourceBytes,
		MaximumSourcePixels:          limits.MaximumSourcePixels,
		MaximumSourceDimension:       limits.MaximumSourceDimension,
		MaximumDerivativeBytes:       limits.MaximumDerivativeBytes,
		MaximumDecodeBytes:           limits.MaximumDecodeBytes,
		MaximumActiveMediaJobs:       limits.MaximumActiveMediaJobs,
		MaximumNativeThreadsPerJob:   limits.MaximumNativeThreadsPerJob,
	}
}

func projectMediaRuntimeCapabilities(facts mediaruntime.CapabilityFacts) mediaRuntimeCapabilitiesDTO {
	return mediaRuntimeCapabilitiesDTO{
		ReleaseSuiteSuccess: facts.ReleaseSuiteSuccess,
		JPEGQualified:       facts.JPEGQualified,
		WebPQualified:       facts.WebPQualified,
		AVIFQualified:       facts.AVIFQualified,
		JPEGXLQualified:     facts.JPEGXLQualified,
		ICCQualified:        facts.ICCQualified,
		RAWQualified:        facts.RAWQualified,
	}
}

func normalizeMediaRuntimeValidation(profileID string, report media.DoctorReport, artifactDigest string) mediaruntime.ValidationInput {
	// The release suite qualifies the installed RAW stack, not a real-camera
	// decode. RawDecodeQualified is intentionally cohort-only evidence; the
	// release fact requires the enabled loader and the supported helper
	// capability that the release probe actually establishes.
	facts := mediaruntime.CapabilityFacts{}
	if report.Suite == media.DoctorSuiteRelease && validMediaRuntimeArtifactDigest(artifactDigest) {
		facts.ReleaseSuiteSuccess = report.Status == "ok"
		facts.JPEGQualified = codecWasQualified(report.Codecs, "jpeg")
		facts.WebPQualified = codecWasQualified(report.Codecs, "webp")
		facts.AVIFQualified = codecWasQualified(report.Codecs, "avif")
		facts.JPEGXLQualified = codecWasQualified(report.Codecs, "jpeg-xl")
		facts.ICCQualified = report.ColorProfile != nil && report.ColorProfile.Status == "ok"
		facts.RAWQualified = report.LibRaw.Status == "ok" && report.LibRaw.RAWEnabled &&
			report.LibRaw.DCRawLoadRegistered && report.LibRaw.CaptureMetadataContract == media.RawCaptureMetadataContract
	}
	status := "error"
	if validMediaRuntimeArtifactDigest(artifactDigest) && report.Suite == media.DoctorSuiteRelease && report.Status == "ok" && exactReleaseCodecSet(report.Codecs) &&
		facts.ReleaseSuiteSuccess && facts.ICCQualified && facts.RAWQualified {
		status = "ok"
	}
	if !validMediaRuntimeArtifactDigest(artifactDigest) {
		artifactDigest = ""
	}
	return mediaruntime.ValidationInput{
		ProfileID: profileID, ExpectedMediaStackIdentity: runtimecontract.MediaStackIdentity,
		Status: status, Facts: facts, ArtifactDigest: artifactDigest,
	}
}

func codecWasQualified(codecs []media.CodecProbe, name string) bool {
	for _, codec := range codecs {
		if codec.Name == name && codec.Status == "ok" {
			return true
		}
	}
	return false
}

func exactReleaseCodecSet(codecs []media.CodecProbe) bool {
	if len(codecs) != 4 {
		return false
	}
	wanted := map[string]bool{"jpeg": false, "webp": false, "avif": false, "jpeg-xl": false}
	for _, codec := range codecs {
		if _, ok := wanted[codec.Name]; !ok || wanted[codec.Name] || codec.Status != "ok" {
			return false
		}
		wanted[codec.Name] = true
	}
	for _, present := range wanted {
		if !present {
			return false
		}
	}
	return true
}

func validateMediaRuntimeLimits(limits mediaruntime.Limits) error {
	if limits.MaximumInspectionSourceBytes < 1 || limits.MaximumInspectionSourceBytes > 1<<40 {
		return errors.New("--maximum-inspection-source-bytes must be between 1 and 1099511627776")
	}
	if limits.MaximumSourcePixels < 1 || limits.MaximumSourcePixels > 2_000_000_000 {
		return errors.New("--maximum-source-pixels must be between 1 and 2000000000")
	}
	if limits.MaximumSourceDimension < 1 || limits.MaximumSourceDimension > 1_000_000 {
		return errors.New("--maximum-source-dimension must be between 1 and 1000000")
	}
	if limits.MaximumDerivativeBytes < 1 || limits.MaximumDerivativeBytes > 2<<30 {
		return errors.New("--maximum-derivative-bytes must be between 1 and 2147483648")
	}
	if limits.MaximumDecodeBytes < 512<<20 || limits.MaximumDecodeBytes > 5<<30 {
		return errors.New("--maximum-decode-bytes must be between 536870912 and 5368709120")
	}
	if limits.MaximumActiveMediaJobs < 1 || limits.MaximumActiveMediaJobs > 8 {
		return errors.New("--maximum-active-media-jobs must be between 1 and 8")
	}
	if limits.MaximumNativeThreadsPerJob < 1 || limits.MaximumNativeThreadsPerJob > 64 {
		return errors.New("--maximum-native-threads-per-job must be between 1 and 64")
	}
	if limits.MaximumActiveMediaJobs >= 2 && limits.MaximumDecodeBytes < mediaruntime.InspectionDecodeReservationBytes+(512<<20) {
		return errors.New("--maximum-decode-bytes must leave the inspection reservation plus one 512 MiB job")
	}
	return nil
}

func validateMediaRuntimeTimeout(timeout time.Duration) error {
	if timeout < time.Second || timeout > maximumMediaRuntimeTimeout {
		return fmt.Errorf("--timeout must be between 1s and %s", maximumMediaRuntimeTimeout)
	}
	return nil
}

func mediaRuntimeSignalContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	root, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	bounded, cancel := context.WithTimeout(root, timeout)
	return bounded, func() {
		cancel()
		stopSignals()
	}
}

func mediaRuntimeValidationOperationError(status string, operationErr error) error {
	if operationErr != nil {
		return operationErr
	}
	if status != "ok" {
		return errMediaRuntimeValidationFailed
	}
	return nil
}
