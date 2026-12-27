package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

const (
	setupApplyVersion = 1
	// This mirrors the sealed media builder's fixed 45-minute allowance. It is
	// command-local rather than an exported knob: the CLI merely leaves enough
	// overall time for that stage and the sequential coordinator stages.
	minimumSetupApplyMediaBuildBudget = 45 * time.Minute
	defaultSetupApplyTimeout          = 60 * time.Minute
	maximumSetupApplyTimeout          = 90 * time.Minute
)

var errSetupApplyUnavailable = setupapply.ErrInitialApplyUnavailable

// setupApplyStatus is a small, closed operator-facing result. It intentionally
// excludes paths, origins, key IDs, release identities, and diagnostics.
type setupApplyStatus string

const (
	setupApplyStatusInvalidInput     setupApplyStatus = "setup_apply_invalid_input"
	setupApplyStatusConflict         setupApplyStatus = "setup_apply_conflict"
	setupApplyStatusUnsafe           setupApplyStatus = "setup_apply_unsafe"
	setupApplyStatusTrustUnavailable setupApplyStatus = "release_trust_unavailable"
	setupApplyStatusUnsupported      setupApplyStatus = "setup_apply_unsupported"
	setupApplyStatusUnavailable      setupApplyStatus = "setup_apply_unavailable"
	setupApplyStatusCompleted        setupApplyStatus = "setup_apply_completed"
	setupApplyStatusPendingRecovery  setupApplyStatus = "pending_recovery"
)

type setupApplyDTO struct {
	Version int                  `json:"version"`
	Status  setupApplyStatus     `json:"status"`
	Stages  *setupApplyStagesDTO `json:"stages,omitempty"`
}

// setupApplyStagesDTO mirrors only the coordinator's closed durable-stage
// outcomes. It deliberately has no partial error, path, release, trust, key,
// origin, operation, proof, or child-process field.
type setupApplyStagesDTO struct {
	Authority   setupapply.InitialApplyStageStatus `json:"authority"`
	Identity    setupapply.InitialApplyStageStatus `json:"identity"`
	KeyMaterial setupapply.InitialApplyStageStatus `json:"key_material"`
	PostgreSQL  setupapply.InitialApplyStageStatus `json:"postgresql"`
	Runtime     setupapply.InitialApplyStageStatus `json:"runtime"`
	Release     setupapply.InitialApplyStageStatus `json:"release"`
	Media       setupapply.InitialApplyStageStatus `json:"media"`
	LocalAI     setupapply.InitialApplyStageStatus `json:"local_ai"`
	Activation  setupapply.InitialApplyStageStatus `json:"activation"`
	Bootstrap   setupapply.InitialApplyStageStatus `json:"bootstrap"`
}

type setupApplyDependencies struct {
	admit                 func(context.Context, setupapply.InitialOptions, string) (setupapply.InitialPlan, setupapply.InitialReleaseAdmissionResult, error)
	initialTrustAvailable func() bool
	prevalidate           func(setupapply.InitialOptions, string) error
	newSignalScope        func() (context.Context, context.CancelFunc)
	apply                 func(context.Context, setupapply.InitialPlan, string) (setupapply.InitialApplyResult, error)
}

func runSetupApply(args []string, stdout io.Writer, stderr io.Writer) error {
	return runSetupApplyWithDependencies(args, stdout, stderr, newSetupApplyProductionDependencies())
}

func newSetupApplyProductionDependencies() setupApplyDependencies {
	return setupApplyDependencies{
		admit:                 setupapply.BuildInitialPlanFromAdmittedRelease,
		initialTrustAvailable: setupapply.InitialReleaseTrustAvailable,
		prevalidate:           setupapply.ValidateInitialAdmissionOptions,
		newSignalScope: func() (context.Context, context.CancelFunc) {
			return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		},
		apply: func(ctx context.Context, plan setupapply.InitialPlan, sourceDirectory string) (setupapply.InitialApplyResult, error) {
			return setupapply.ApplyInitial(ctx, plan, sourceDirectory, newSetupDatabaseInitializeRunner(), newSetupBootstrapIssueRunner())
		},
	}
}

// runSetupApplyWithDependencies keeps the parser, admission, and coordinator
// handoff testable. The production callback constructs only the two fixed
// service-identity bridges after the official-trust admission gate succeeds.
func runSetupApplyWithDependencies(args []string, stdout io.Writer, stderr io.Writer, dependencies setupApplyDependencies) error {
	if stdout == nil || stderr == nil {
		return errSetupApplyUnavailable
	}
	flags := flag.NewFlagSet("galleryd setup apply", flag.ContinueOnError)
	// The standard flag package includes supplied values in diagnostics. Setup
	// apply is deliberately a closed/redacted operator surface, so parse into
	// a private sink and return only the typed status below.
	flags.SetOutput(io.Discard)
	jsonOutput := setupApplyBoolFlag{}
	releaseDirectory := setupApplyStringFlag{}
	publicOrigin := setupApplyStringFlag{}
	activeKeyID := setupApplyStringFlag{}
	nextcloudOrigin := setupApplyStringFlag{}
	dataRoot := setupApplyStringFlag{}
	listenOrigin := setupApplyStringFlag{}
	profile := setupApplyStringFlag{}
	localAI := setupApplyBoolFlag{}
	mapProfile := setupApplyStringFlag{}
	mapStylePath := setupApplyStringFlag{}
	mapAttribution := setupApplyStringFlag{}
	mapAttributionURL := setupApplyStringFlag{}
	mapCenter := setupApplyStringFlag{}
	mapInitialZoom := setupApplyStringFlag{}
	mapBounds := setupApplyStringFlag{}
	mapMinZoom := setupApplyStringFlag{}
	mapMaxZoom := setupApplyStringFlag{}
	timeout := setupApplyDurationFlag{value: defaultSetupApplyTimeout}
	flags.Var(&jsonOutput, "json", "write the closed result as JSON")
	flags.Var(&releaseDirectory, "release-dir", "absolute unpacked signed release directory (required)")
	flags.Var(&publicOrigin, "public-origin", "canonical public origin (required)")
	flags.Var(&activeKeyID, "active-key-id", "sealed initial credential key ID (required)")
	flags.Var(&nextcloudOrigin, "nextcloud-origin", "single setup-allowed Nextcloud origin (optional)")
	flags.Var(&dataRoot, "data-root", "Carlina data root (default: /srv/nc-gallery)")
	flags.Var(&listenOrigin, "listen-origin", "loopback listener origin (default: http://127.0.0.1:8088)")
	flags.Var(&profile, "profile", "supported profile (default: ubuntu-24.04)")
	flags.Var(&localAI, "local-ai", "include local CPU search: about 1.8 GB download, 3 GB installed plus free working space; model service memory limit 4 GiB (optional)")
	flags.Var(&mapProfile, "map-profile", "map profile: disabled or open-vector (default: disabled)")
	flags.Var(&mapStylePath, "map-style-path", "same-origin absolute open-vector style path")
	flags.Var(&mapAttribution, "map-attribution", "required open-vector attribution text")
	flags.Var(&mapAttributionURL, "map-attribution-url", "optional HTTPS open-vector attribution URL")
	flags.Var(&mapCenter, "map-center", "open-vector center longitude,latitude")
	flags.Var(&mapInitialZoom, "map-initial-zoom", "open-vector initial zoom")
	flags.Var(&mapBounds, "map-bounds", "optional open-vector west,south,east,north bounds")
	flags.Var(&mapMinZoom, "map-min-zoom", "optional open-vector minimum zoom")
	flags.Var(&mapMaxZoom, "map-max-zoom", "optional open-vector maximum zoom")
	flags.Var(&timeout, "timeout", "bounded overall admission timeout")
	if len(args) == 1 && args[0] == "--help" {
		if _, err := fmt.Fprintln(stdout, "Usage: galleryd setup apply --release-dir PATH --public-origin ORIGIN --active-key-id ID [options]"); err != nil {
			return err
		}
		flags.SetOutput(stdout)
		flags.PrintDefaults()
		return nil
	}
	if dependencies.admit == nil || dependencies.initialTrustAvailable == nil || dependencies.prevalidate == nil || dependencies.newSignalScope == nil {
		return errSetupApplyUnavailable
	}
	if err := flags.Parse(args); err != nil {
		return writeSetupApplyFailure(stdout, jsonOutput.value, setupApplyStatusInvalidInput, setupapply.ErrInvalidInput)
	}
	if flags.NArg() != 0 {
		return writeSetupApplyFailure(stdout, jsonOutput.value, setupApplyStatusInvalidInput, setupapply.ErrInvalidInput)
	}
	if !releaseDirectory.set || !publicOrigin.set || !activeKeyID.set {
		return writeSetupApplyFailure(stdout, jsonOutput.value, setupApplyStatusInvalidInput, setupapply.ErrInvalidInput)
	}
	if timeout.value <= 0 || timeout.value > maximumSetupApplyTimeout {
		return writeSetupApplyFailure(stdout, jsonOutput.value, setupApplyStatusInvalidInput, setupapply.ErrInvalidInput)
	}
	selectedMapProfile, selectedOpenVector, err := setupApplyMapAuthority(
		mapProfile, mapStylePath, mapAttribution, mapAttributionURL, mapCenter, mapInitialZoom, mapBounds, mapMinZoom, mapMaxZoom,
	)
	if err != nil {
		return writeSetupApplyFailure(stdout, jsonOutput.value, setupApplyStatusInvalidInput, setupapply.ErrInvalidInput)
	}
	options := setupapply.InitialOptions{
		Profile:       setup.Profile(profile.value),
		DataRoot:      dataRoot.value,
		PublicOrigin:  publicOrigin.value,
		ListenOrigin:  listenOrigin.value,
		ActiveKeyID:   activeKeyID.value,
		MapProfile:    selectedMapProfile,
		MapOpenVector: selectedOpenVector,
		LocalAI:       localAI.value,
	}
	if nextcloudOrigin.set {
		options.AllowedNextcloudOrigins = []string{nextcloudOrigin.value}
	}
	if !dependencies.initialTrustAvailable() {
		return writeSetupApplyFailure(stdout, jsonOutput.value, setupApplyStatusTrustUnavailable, setupapply.ErrReleaseTrustUnavailable)
	}
	if err := dependencies.prevalidate(options, releaseDirectory.value); err != nil {
		return writeSetupApplyFailure(stdout, jsonOutput.value, setupApplyStatusInvalidInput, err)
	}

	base, stop := dependencies.newSignalScope()
	if base == nil || stop == nil {
		return errSetupApplyUnavailable
	}
	defer stop()
	ctx, cancel := context.WithTimeout(base, timeout.value)
	defer cancel()
	plan, admission, err := dependencies.admit(ctx, options, releaseDirectory.value)
	if err != nil || admission.Status != setupapply.InitialReleaseAdmissionStatusAdmitted {
		return writeSetupApplyFailure(stdout, jsonOutput.value, setupApplyStatusForError(err), setupApplyErrorForError(err))
	}
	if err := setupapply.ValidateInitialReleaseDirectory(plan, releaseDirectory.value); err != nil {
		return writeSetupApplyFailure(stdout, jsonOutput.value, setupApplyStatusInvalidInput, err)
	}
	if dependencies.apply == nil {
		return writeSetupApplyFailure(stdout, jsonOutput.value, setupApplyStatusUnavailable, errSetupApplyUnavailable)
	}
	result, err := dependencies.apply(ctx, plan, releaseDirectory.value)
	if errors.Is(err, setupapply.ErrBootstrapPending) {
		return writeSetupApplyResult(stdout, jsonOutput.value, setupApplyStatusPendingRecovery, result, setupapply.ErrBootstrapPending)
	}
	if err != nil {
		return writeSetupApplyFailure(stdout, jsonOutput.value, setupApplyStatusForError(err), setupApplyErrorForError(err))
	}
	return writeSetupApplyResult(stdout, jsonOutput.value, setupApplyStatusCompleted, result, nil)
}

func setupApplyMapAuthority(
	profile, stylePath, attribution, attributionURL, center, initialZoom, bounds, minZoom, maxZoom setupApplyStringFlag,
) (string, *config.OpenVectorMapConfig, error) {
	facts := []setupApplyStringFlag{stylePath, attribution, attributionURL, center, initialZoom, bounds, minZoom, maxZoom}
	hasFacts := false
	for _, fact := range facts {
		if fact.set {
			hasFacts = true
			if fact.value == "" {
				return "", nil, setupapply.ErrInvalidInput
			}
		}
	}
	selected := "disabled"
	if profile.set {
		selected = profile.value
	}
	if selected == "disabled" {
		if hasFacts {
			return "", nil, setupapply.ErrInvalidInput
		}
		return selected, nil, nil
	}
	if selected != "open-vector" || !stylePath.set || !attribution.set || !center.set || !initialZoom.set {
		return "", nil, setupapply.ErrInvalidInput
	}
	values := map[string]string{
		config.MapStylePathEnv:   stylePath.value,
		config.MapAttributionEnv: attribution.value,
		config.MapCenterEnv:      center.value,
		config.MapInitialZoomEnv: initialZoom.value,
	}
	for _, optional := range []struct {
		flag setupApplyStringFlag
		key  string
	}{
		{attributionURL, config.MapAttributionURLEnv}, {bounds, config.MapBoundsEnv},
		{minZoom, config.MapMinZoomEnv}, {maxZoom, config.MapMaxZoomEnv},
	} {
		if optional.flag.set {
			values[optional.key] = optional.flag.value
		}
	}
	parsed, err := config.ParseOpenVectorMapConfig(func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	})
	if err != nil {
		return "", nil, setupapply.ErrInvalidInput
	}
	return selected, &parsed, nil
}

func writeSetupApplyFailure(stdout io.Writer, jsonOutput bool, status setupApplyStatus, result error) error {
	if err := writeSetupApplyDTO(stdout, jsonOutput, status, nil); err != nil {
		return err
	}
	return result
}

func writeSetupApplyResult(stdout io.Writer, jsonOutput bool, status setupApplyStatus, result setupapply.InitialApplyResult, applyErr error) error {
	stages, ok := setupApplyStages(result)
	if !ok {
		return writeSetupApplyFailure(stdout, jsonOutput, setupApplyStatusUnavailable, errSetupApplyUnavailable)
	}
	if err := writeSetupApplyDTO(stdout, jsonOutput, status, &stages); err != nil {
		return err
	}
	return applyErr
}

func writeSetupApplyDTO(stdout io.Writer, jsonOutput bool, status setupApplyStatus, stages *setupApplyStagesDTO) error {
	if jsonOutput {
		if err := json.NewEncoder(stdout).Encode(setupApplyDTO{Version: setupApplyVersion, Status: status, Stages: stages}); err != nil {
			return errors.New("write setup apply result")
		}
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "setup apply: %s\n", status); err != nil {
		return errors.New("write setup apply result")
	}
	if stages != nil {
		if _, err := fmt.Fprintf(stdout, "authority: %s\nidentity: %s\nkey_material: %s\npostgresql: %s\nruntime: %s\nrelease: %s\nmedia: %s\nactivation: %s\nbootstrap: %s\n",
			stages.Authority, stages.Identity, stages.KeyMaterial, stages.PostgreSQL, stages.Runtime, stages.Release, stages.Media, stages.Activation, stages.Bootstrap); err != nil {
			return errors.New("write setup apply result")
		}
	}
	return nil
}

func setupApplyStages(result setupapply.InitialApplyResult) (setupApplyStagesDTO, bool) {
	stages := setupApplyStagesDTO{
		Authority: result.Authority, Identity: result.Identity, KeyMaterial: result.KeyMaterial, PostgreSQL: result.PostgreSQL,
		Runtime: result.Runtime, Release: result.Release, Media: result.Media, LocalAI: result.LocalAI, Activation: result.Activation, Bootstrap: result.Bootstrap,
	}
	for _, status := range []setupapply.InitialApplyStageStatus{
		stages.Authority, stages.Identity, stages.KeyMaterial, stages.PostgreSQL, stages.Runtime,
		stages.Release, stages.Media, stages.LocalAI, stages.Activation, stages.Bootstrap,
	} {
		switch status {
		case setupapply.InitialApplyStageNotApplicable, setupapply.InitialApplyStageCompleted,
			setupapply.InitialApplyStageUnchanged, setupapply.InitialApplyStagePendingRecovery:
		default:
			return setupApplyStagesDTO{}, false
		}
	}
	return stages, true
}

func setupApplyStatusForError(err error) setupApplyStatus {
	switch {
	case errors.Is(err, setupapply.ErrReleaseTrustUnavailable):
		return setupApplyStatusTrustUnavailable
	case errors.Is(err, setupapply.ErrInvalidInput):
		return setupApplyStatusInvalidInput
	case errors.Is(err, setupapply.ErrConflict):
		return setupApplyStatusConflict
	case errors.Is(err, setupapply.ErrUnsafe):
		return setupApplyStatusUnsafe
	case errors.Is(err, setupapply.ErrUnsupported):
		return setupApplyStatusUnsupported
	default:
		return setupApplyStatusUnavailable
	}
}

func setupApplyErrorForError(err error) error {
	switch {
	case errors.Is(err, setupapply.ErrReleaseTrustUnavailable),
		errors.Is(err, setupapply.ErrInvalidInput),
		errors.Is(err, setupapply.ErrConflict),
		errors.Is(err, setupapply.ErrUnsafe),
		errors.Is(err, setupapply.ErrUnsupported):
		return err
	default:
		return errSetupApplyUnavailable
	}
}

type setupApplyStringFlag struct {
	value string
	set   bool
}

func (value *setupApplyStringFlag) String() string { return value.value }

func (value *setupApplyStringFlag) Set(next string) error {
	if value == nil || value.set {
		return errors.New("duplicate setup apply flag")
	}
	value.value = next
	value.set = true
	return nil
}

type setupApplyDurationFlag struct {
	value time.Duration
	set   bool
}

func (value *setupApplyDurationFlag) String() string {
	if value == nil {
		return ""
	}
	return value.value.String()
}

func (value *setupApplyDurationFlag) Set(next string) error {
	if value == nil || value.set {
		return errors.New("duplicate setup apply flag")
	}
	parsed, err := time.ParseDuration(next)
	if err != nil {
		return errors.New("invalid setup apply timeout")
	}
	value.value = parsed
	value.set = true
	return nil
}

type setupApplyBoolFlag struct {
	value bool
	set   bool
}

func (value *setupApplyBoolFlag) String() string {
	if value == nil {
		return "false"
	}
	return strconv.FormatBool(value.value)
}

func (value *setupApplyBoolFlag) Set(next string) error {
	if value == nil || value.set {
		return errors.New("duplicate setup apply flag")
	}
	parsed, err := strconv.ParseBool(next)
	if err != nil {
		return errors.New("invalid setup apply JSON flag")
	}
	value.value = parsed
	value.set = true
	return nil
}

func (value *setupApplyBoolFlag) IsBoolFlag() bool { return true }
