package setupapply

import (
	"context"
	"errors"
	"path/filepath"
)

// InitialHostPreflight is the one explicit read-only host qualification
// dependency of the initial mutation coordinator. Implementations must not
// acquire the setup lock or mutate authority, services, storage, keys, or the
// database. NewInitialHostPreflight supplies the fixed Linux/WSL implementation
// used by ApplyInitial after signed release admission.
type InitialHostPreflight interface {
	PreflightInitialHost(context.Context, InitialPlan) error
}

// InitialApplyStageStatus is a closed coordinator outcome. It never exposes a
// path, source identity, operation ID, key ID, proof, or host diagnostic.
type InitialApplyStageStatus string

const (
	InitialApplyStageNotApplicable   InitialApplyStageStatus = "not_applicable"
	InitialApplyStageCompleted       InitialApplyStageStatus = "completed"
	InitialApplyStageUnchanged       InitialApplyStageStatus = "unchanged"
	InitialApplyStagePendingRecovery InitialApplyStageStatus = "pending_recovery"
)

// InitialApplyResult is deliberately limited to durable-stage outcomes. A
// non-nil error always means a later rerun/recovery must re-observe authority;
// it does not imply rollback or expose partial host details.
type InitialApplyResult struct {
	Authority   InitialApplyStageStatus
	Identity    InitialApplyStageStatus
	KeyMaterial InitialApplyStageStatus
	PostgreSQL  InitialApplyStageStatus
	Runtime     InitialApplyStageStatus
	Release     InitialApplyStageStatus
	LocalAI     InitialApplyStageStatus
	Media       InitialApplyStageStatus
	Activation  InitialApplyStageStatus
	Bootstrap   InitialApplyStageStatus
}

// ApplyInitial runs the fixed, crash-resumable first-install coordinator after
// a caller has completed signed release admission. It accepts only the sealed
// plan, an explicit absolute local source directory, and the two reviewed
// service-identity child bridges. Paths, locks, trust, commands, operation
// IDs, lifecycle configuration, and proof values remain fixed and internal.
//
// Linux/WSL composes the one common setup lock around authority, identity/data,
// key material, PostgreSQL, runtime files, signed release publication, media,
// activation, and bootstrap proof. Other platforms fail closed.
func ApplyInitial(
	ctx context.Context,
	plan InitialPlan,
	sourceDirectory string,
	initializer ReleaseDatabaseInitializer,
	issuer BootstrapProofIssuer,
) (InitialApplyResult, error) {
	return applyInitialProduction(ctx, plan, sourceDirectory, initializer, issuer)
}

// initialApplySource is a sealed source identity retained only inside the
// coordinator seam. Its close function owns descriptor cleanup from the
// read-only source preflight; neither field reaches a public result.
type initialApplySource struct {
	close  func()
	opaque any
}

// initialApplyReleaseProgress is derived only from protected release state
// while the common lock is held. It prevents a switched/ready candidate rerun
// from attempting prepared-only media convergence again.
type initialApplyReleaseProgress uint8

const (
	initialApplyReleaseNeedsPublish initialApplyReleaseProgress = iota + 1
	initialApplyReleaseNeedsActivation
	initialApplyReleaseAccepted
)

// initialApplyConfig is private on purpose. It gives focused tests a way to
// prove ordering and resumption without adding caller-selected host paths,
// trust maps, release keys, operation IDs, commands, or proof values to the
// public API. A future production composition must adapt the reviewed locked
// primitives into these fixed callbacks, not expose this structure.
type initialApplyConfig struct {
	preflight InitialHostPreflight

	prepareSource   func(context.Context, InitialPlan, string) (initialApplySource, error)
	acquireLock     func(context.Context) (initialApplyLock, error)
	selectOperation func(context.Context, InitialPlan, initialApplySource) (operationID string, progress initialApplyReleaseProgress, err error)

	persistAuthority func(context.Context, InitialPlan, initialApplySource) error
	convergeIdentity func(context.Context, InitialPlan) error
	convergeKey      func(context.Context, InitialPlan) error
	convergePostgres func(context.Context, InitialPlan) error
	convergeRuntime  func(context.Context, InitialPlan) error
	publishRelease   func(context.Context, InitialPlan, string, initialApplySource) error
	convergeLocalAI  func(context.Context) (InitialApplyStageStatus, error)
	verifyLocalAI    func(context.Context) error
	convergeMedia    func(context.Context, InitialPlan, string) error
	activate         func(context.Context, InitialPlan, string) error
	provisionProof   func(context.Context, InitialPlan, string) (BootstrapProofResult, error)
}

type initialApplyLock interface {
	Close() error
}

// initialApplyWithConfig is the single-lock, crash-resumable initial mutation
// state machine. Its configuration remains internal so the public entry point
// cannot select a filesystem, trust, command, lifecycle, or operation policy.
func initialApplyWithConfig(ctx context.Context, plan InitialPlan, sourceDirectory string, config initialApplyConfig) (InitialApplyResult, error) {
	result := newInitialApplyResult()
	if err := validateInitialPlan(plan); err != nil {
		return result, err
	}
	if ctx == nil || ctx.Err() != nil || config.preflight == nil || config.prepareSource == nil || config.acquireLock == nil ||
		config.selectOperation == nil || config.persistAuthority == nil || config.convergeIdentity == nil || config.convergeKey == nil ||
		config.convergePostgres == nil || config.convergeRuntime == nil || config.publishRelease == nil || config.convergeMedia == nil ||
		config.activate == nil || config.provisionProof == nil {
		return result, ErrUnavailable
	}
	if plan.Authority.Installation.LocalAI && (config.convergeLocalAI == nil || config.verifyLocalAI == nil) {
		return result, ErrUnavailable
	}
	if !filepath.IsAbs(sourceDirectory) {
		return result, ErrInvalidInput
	}

	// Both checks are explicitly read-only and happen before the sole lock.
	// The source adapter is responsible for retaining verified descriptors (if
	// any) until the locked publisher stage completes.
	source, err := config.prepareSource(ctx, plan, sourceDirectory)
	if err != nil {
		return result, normalizeInitialApplyError(err)
	}
	if source.close != nil {
		defer source.close()
	}
	if err := config.preflight.PreflightInitialHost(ctx, plan); err != nil {
		return result, normalizeInitialApplyError(err)
	}
	if err := checkInitialApplyContext(ctx); err != nil {
		return result, err
	}

	lock, err := config.acquireLock(ctx)
	if err != nil || lock == nil {
		return result, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck

	if err := checkInitialApplyContext(ctx); err != nil {
		return result, err
	}
	if err := config.persistAuthority(ctx, plan, source); err != nil {
		return result, normalizeInitialApplyError(err)
	}
	result.Authority = InitialApplyStageCompleted

	for _, stage := range []struct {
		set func(InitialApplyStageStatus)
		run func(context.Context, InitialPlan) error
	}{
		{set: func(status InitialApplyStageStatus) { result.Identity = status }, run: config.convergeIdentity},
		{set: func(status InitialApplyStageStatus) { result.KeyMaterial = status }, run: config.convergeKey},
		{set: func(status InitialApplyStageStatus) { result.PostgreSQL = status }, run: config.convergePostgres},
		{set: func(status InitialApplyStageStatus) { result.Runtime = status }, run: config.convergeRuntime},
	} {
		if err := checkInitialApplyContext(ctx); err != nil {
			return result, err
		}
		if err := stage.run(ctx, plan); err != nil {
			return result, normalizeInitialApplyError(err)
		}
		stage.set(InitialApplyStageCompleted)
	}

	// Operation selection occurs only after authority genesis and while the
	// single lock is held. Its adapter must reuse an exact candidate/current
	// identity or create a fresh UUIDv4 from crypto/rand; callers cannot supply
	// or observe that value.
	if err := checkInitialApplyContext(ctx); err != nil {
		return result, err
	}
	operationID, progress, err := config.selectOperation(ctx, plan, source)
	if err != nil {
		return result, normalizeInitialApplyError(err)
	}
	if operationID == "" {
		return result, ErrUnavailable
	}

	runLocalAI := func() error {
		if !plan.Authority.Installation.LocalAI {
			return nil
		}
		if err := checkInitialApplyContext(ctx); err != nil {
			return err
		}
		status, err := config.convergeLocalAI(ctx)
		if err != nil {
			return normalizeInitialApplyError(err)
		}
		if status != InitialApplyStageCompleted && status != InitialApplyStageUnchanged {
			return ErrUnavailable
		}
		result.LocalAI = status
		return nil
	}
	switch progress {
	case initialApplyReleaseAccepted:
		if plan.Authority.Installation.LocalAI {
			if err := config.verifyLocalAI(ctx); err != nil {
				return result, normalizeInitialApplyError(err)
			}
			result.LocalAI = InitialApplyStageUnchanged
		}
		result.Release = InitialApplyStageUnchanged
		result.Media = InitialApplyStageNotApplicable
		result.Activation = InitialApplyStageNotApplicable
	case initialApplyReleaseNeedsPublish:
		for _, stage := range []struct {
			set func(InitialApplyStageStatus)
			run func(context.Context, InitialPlan, string) error
		}{
			{set: func(status InitialApplyStageStatus) { result.Release = status }, run: func(ctx context.Context, plan InitialPlan, operationID string) error {
				return config.publishRelease(ctx, plan, operationID, source)
			}},
			{set: func(status InitialApplyStageStatus) { result.Media = status }, run: config.convergeMedia},
			{set: func(status InitialApplyStageStatus) { result.Activation = status }, run: func(ctx context.Context, plan InitialPlan, operationID string) error {
				if err := runLocalAI(); err != nil {
					return err
				}
				if err := checkInitialApplyContext(ctx); err != nil {
					return err
				}
				return config.activate(ctx, plan, operationID)
			}},
		} {
			if err := checkInitialApplyContext(ctx); err != nil {
				return result, err
			}
			if err := stage.run(ctx, plan, operationID); err != nil {
				return result, normalizeInitialApplyError(err)
			}
			stage.set(InitialApplyStageCompleted)
		}
	case initialApplyReleaseNeedsActivation:
		if err := runLocalAI(); err != nil {
			return result, err
		}
		result.Release = InitialApplyStageUnchanged
		result.Media = InitialApplyStageNotApplicable
		if err := checkInitialApplyContext(ctx); err != nil {
			return result, err
		}
		if err := config.activate(ctx, plan, operationID); err != nil {
			return result, normalizeInitialApplyError(err)
		}
		result.Activation = InitialApplyStageCompleted
	default:
		return result, ErrUnavailable
	}

	if err := checkInitialApplyContext(ctx); err != nil {
		return result, err
	}
	proof, err := config.provisionProof(ctx, plan, operationID)
	if err != nil {
		if errors.Is(err, ErrBootstrapPending) || proof.Status == BootstrapProofStatusPendingRecovery {
			result.Bootstrap = InitialApplyStagePendingRecovery
			return result, ErrBootstrapPending
		}
		return result, normalizeInitialApplyError(err)
	}
	switch proof.Status {
	case BootstrapProofStatusCreated:
		result.Bootstrap = InitialApplyStageCompleted
	case BootstrapProofStatusUnchanged, BootstrapProofStatusClosed:
		result.Bootstrap = InitialApplyStageUnchanged
	case BootstrapProofStatusPendingRecovery:
		result.Bootstrap = InitialApplyStagePendingRecovery
		return result, ErrBootstrapPending
	default:
		return result, ErrUnavailable
	}
	return result, nil
}

func newInitialApplyResult() InitialApplyResult {
	return InitialApplyResult{
		Authority:   InitialApplyStageNotApplicable,
		Identity:    InitialApplyStageNotApplicable,
		KeyMaterial: InitialApplyStageNotApplicable,
		PostgreSQL:  InitialApplyStageNotApplicable,
		Runtime:     InitialApplyStageNotApplicable,
		Release:     InitialApplyStageNotApplicable,
		LocalAI:     InitialApplyStageNotApplicable,
		Media:       InitialApplyStageNotApplicable,
		Activation:  InitialApplyStageNotApplicable,
		Bootstrap:   InitialApplyStageNotApplicable,
	}
}

func checkInitialApplyContext(ctx context.Context) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	return nil
}

func normalizeInitialApplyError(err error) error {
	if err == nil {
		return ErrUnavailable
	}
	if errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrConflict) || errors.Is(err, ErrUnsafe) || errors.Is(err, ErrUnavailable) ||
		errors.Is(err, ErrUnsupported) || errors.Is(err, ErrLockUnavailable) || errors.Is(err, ErrBootstrapPending) {
		return err
	}
	return ErrUnavailable
}
