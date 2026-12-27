//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const (
	mediaStackBuildTimeout = 45 * time.Minute
	mediaStackOutputLimit  = 64 << 10
	mediaStackBuildJobs    = 2
)

// mediaStackObservation is deliberately narrower than a filesystem report:
// a verifier can say only absent, exact, or conflict. It cannot feed paths or
// metadata back into the public setup surface.
type mediaStackObservation uint8

const (
	mediaStackAbsent mediaStackObservation = iota + 1
	mediaStackExact
	mediaStackConflict
)

type mediaStackBuildObservation uint8

const (
	mediaStackBuildCreated mediaStackBuildObservation = iota + 1
	mediaStackBuildUnchanged
	mediaStackBuildConflict
)

// mediaStackRunRequest is the closed subprocess contract. BuilderPath is
// constructed only from a verified signed release and sealed release state;
// the retained descriptors pin the checked builder inputs until the child
// returns. They do not provide execution bytes: Bash reopens BuilderPath under
// the setup lock, where the verified release tree is root-owned and immutable.
// There is deliberately no caller command, path, argument, or environment.
type mediaStackRunRequest struct {
	Root             string
	BuilderPath      string
	Jobs             int
	Environment      []string
	WorkingDirectory string
	OutputLimit      int
	descriptors      []*os.File
}

type mediaStackRunner interface {
	run(context.Context, mediaStackRunRequest) (mediaStackBuildObservation, error)
	verify(context.Context, mediaStackRunRequest) (mediaStackObservation, error)
}

type mediaStackConfig struct {
	requireRoot       bool
	isRoot            func() bool
	production        bool
	publisher         releasePublisherConfig
	runner            mediaStackRunner
	qualify           func(context.Context, InitialPlan) error
	timeout           time.Duration
	beforeBuilderHash func()
}

type mediaStackTarget uint8

const (
	mediaStackTargetPrepared mediaStackTarget = iota + 1
	mediaStackTargetCurrent
	mediaStackTargetRestoreCandidate
)

func convergePreparedMediaStack(ctx context.Context, plan InitialPlan, operationID string) (MediaStackResult, error) {
	return convergeReleaseMediaStack(ctx, plan, operationID, mediaStackTargetPrepared, productionMediaStackConfig())
}

func convergeCurrentMediaStack(ctx context.Context, plan InitialPlan) (MediaStackResult, error) {
	return convergeReleaseMediaStack(ctx, plan, "", mediaStackTargetCurrent, productionMediaStackConfig())
}

func productionMediaStackConfig() mediaStackConfig {
	publisher := productionReleasePublisherConfig()
	return mediaStackConfig{
		requireRoot: true,
		isRoot:      func() bool { return os.Geteuid() == 0 },
		production:  true,
		publisher:   publisher,
		runner:      productionMediaStackRunner{},
		qualify: func(ctx context.Context, plan InitialPlan) error {
			return qualifyCandidateMedia(ctx, plan, productionReleaseMediaConfig())
		},
		timeout: mediaStackBuildTimeout,
	}
}

func convergeReleaseMediaStack(ctx context.Context, plan InitialPlan, operationID string, target mediaStackTarget, config mediaStackConfig) (MediaStackResult, error) {
	if err := validateMediaStackInvocation(ctx, plan, operationID, target, config); err != nil {
		return MediaStackResult{}, err
	}
	lock, err := config.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return MediaStackResult{}, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck
	return convergeReleaseMediaStackLocked(ctx, plan, operationID, target, config)
}

// convergeReleaseMediaStackLocked converges the selected fixed media target
// under an already-held common setup lock. It intentionally never delegates to
// the public wrapper, which would acquire the same lock a second time.
func convergeReleaseMediaStackLocked(ctx context.Context, plan InitialPlan, operationID string, target mediaStackTarget, config mediaStackConfig) (MediaStackResult, error) {
	if err := validateMediaStackInvocation(ctx, plan, operationID, target, config); err != nil {
		return MediaStackResult{}, err
	}
	if err := checkConvergeContext(ctx); err != nil {
		return MediaStackResult{}, err
	}
	if err := rejectIncompleteDefaultUninstallLocked(plan, config.publisher); err != nil {
		return MediaStackResult{}, err
	}
	if err := rejectIncompleteMediaStackUpgradeLocked(plan, config.publisher); err != nil {
		return MediaStackResult{}, err
	}
	if err := validateInstalledPublishAuthority(plan, config.publisher); err != nil {
		return MediaStackResult{}, err
	}
	_, _, state, err := readPublishState(plan.Authority.Installation.ReleaseStateFile, config.publisher)
	if err != nil {
		return MediaStackResult{}, err
	}
	binding, err := selectMediaStackRelease(state, target, operationID)
	if err != nil {
		return MediaStackResult{}, err
	}
	inputs, request, err := openVerifiedMediaStackInputs(ctx, plan, binding, config)
	if err != nil {
		return MediaStackResult{}, err
	}
	defer inputs.close()

	buildContext, cancel := context.WithTimeout(ctx, config.timeout)
	defer cancel()
	observation, err := config.runner.verify(buildContext, request)
	if err != nil || buildContext.Err() != nil {
		return MediaStackResult{}, ErrUnavailable
	}
	switch observation {
	case mediaStackExact:
		if err := config.qualify(buildContext, plan); err != nil || buildContext.Err() != nil {
			return MediaStackResult{}, ErrUnavailable
		}
		return MediaStackResult{Status: StatusUnchanged}, nil
	case mediaStackConflict:
		return MediaStackResult{}, ErrConflict
	case mediaStackAbsent:
		// The fixed builder may now create the sole supported root.
	default:
		return MediaStackResult{}, ErrUnavailable
	}

	build, err := config.runner.run(buildContext, request)
	if err != nil || buildContext.Err() != nil {
		return MediaStackResult{}, ErrUnavailable
	}
	if build != mediaStackBuildCreated && build != mediaStackBuildUnchanged && build != mediaStackBuildConflict {
		return MediaStackResult{}, ErrUnavailable
	}
	if err := checkConvergeContext(ctx); err != nil {
		return MediaStackResult{}, err
	}
	observation, err = config.runner.verify(buildContext, request)
	if err != nil || buildContext.Err() != nil {
		return MediaStackResult{}, ErrUnavailable
	}
	switch observation {
	case mediaStackExact:
		if err := config.qualify(buildContext, plan); err != nil || buildContext.Err() != nil {
			return MediaStackResult{}, ErrUnavailable
		}
		if build == mediaStackBuildCreated {
			return MediaStackResult{Status: StatusCreated}, nil
		}
		// An unchanged build and a no-replace winner both converge to an exact
		// root. Neither is allowed to claim creation from child output alone.
		return MediaStackResult{Status: StatusUnchanged}, nil
	case mediaStackConflict:
		return MediaStackResult{}, ErrConflict
	case mediaStackAbsent:
		if build == mediaStackBuildConflict {
			return MediaStackResult{}, ErrUnavailable
		}
		return MediaStackResult{}, ErrConflict
	default:
		return MediaStackResult{}, ErrUnavailable
	}
}

func validateMediaStackInvocation(ctx context.Context, plan InitialPlan, operationID string, target mediaStackTarget, config mediaStackConfig) error {
	if err := validateInitialPlan(plan); err != nil {
		return err
	}
	if ctx == nil || ctx.Err() != nil || config.isRoot == nil || config.publisher.isRoot == nil || config.publisher.anchor == "" ||
		config.publisher.installation == "" || config.publisher.lockPath == "" || config.publisher.acquireLock == nil || config.publisher.verifyTree == nil ||
		config.runner == nil || config.qualify == nil || config.timeout <= 0 {
		return ErrUnavailable
	}
	if config.requireRoot && (!config.isRoot() || !config.publisher.isRoot()) {
		return ErrUnavailable
	}
	if target != mediaStackTargetPrepared && target != mediaStackTargetCurrent && target != mediaStackTargetRestoreCandidate {
		return ErrInvalidInput
	}
	if ((target == mediaStackTargetPrepared || target == mediaStackTargetRestoreCandidate) && operationID == "") ||
		(target == mediaStackTargetCurrent && operationID != "") {
		return ErrInvalidInput
	}
	document := plan.Authority.Installation
	if config.production && (config.publisher.anchor != "/" || config.publisher.root != (owner{}) || config.publisher.installation != installationAuthorityPath ||
		config.publisher.lockPath != setupLockPath || document.ReleaseRoot != initialReleaseRoot || document.ReleaseStateFile != initialReleaseStateFile ||
		document.CurrentReleaseLink != initialCurrentReleaseLink || document.MediaStackRoot != initialMediaStackRoot || len(config.publisher.trustKeys) == 0) {
		return ErrUnavailable
	}
	return checkConvergeContext(ctx)
}

type mediaStackReleaseBinding struct {
	revision  string
	digest    string
	schemaMin uint32
	schemaMax uint32
}

func selectMediaStackRelease(state setup.ReleaseState, target mediaStackTarget, operationID string) (mediaStackReleaseBinding, error) {
	switch target {
	case mediaStackTargetPrepared:
		candidate := state.Candidate
		if candidate == nil || candidate.Purpose != "" || candidate.Phase != setup.CandidatePhasePrepared || candidate.OperationID != operationID {
			return mediaStackReleaseBinding{}, ErrConflict
		}
		return mediaStackReleaseBinding{revision: candidate.Revision, digest: candidate.ManifestSHA256, schemaMin: candidate.SchemaMin, schemaMax: candidate.SchemaMax}, nil
	case mediaStackTargetCurrent:
		if state.Current == nil || state.Candidate != nil {
			return mediaStackReleaseBinding{}, ErrConflict
		}
		current := state.Current
		return mediaStackReleaseBinding{revision: current.Revision, digest: current.ManifestSHA256, schemaMin: current.SchemaMin, schemaMax: current.SchemaMax}, nil
	case mediaStackTargetRestoreCandidate:
		candidate := state.Candidate
		if candidate == nil || candidate.Purpose != setup.CandidatePurposeRestore || candidate.OperationID != operationID ||
			(candidate.Phase != setup.CandidatePhasePrepared && candidate.Phase != setup.CandidatePhaseSwitched && candidate.Phase != setup.CandidatePhaseReady) {
			return mediaStackReleaseBinding{}, ErrConflict
		}
		return mediaStackReleaseBinding{revision: candidate.Revision, digest: candidate.ManifestSHA256, schemaMin: candidate.SchemaMin, schemaMax: candidate.SchemaMax}, nil
	default:
		return mediaStackReleaseBinding{}, ErrInvalidInput
	}
}

type mediaStackVerifiedInputs struct {
	descriptors []*os.File
}

func (inputs mediaStackVerifiedInputs) close() {
	for index := len(inputs.descriptors) - 1; index >= 0; index-- {
		_ = inputs.descriptors[index].Close()
	}
}

func openVerifiedMediaStackInputs(ctx context.Context, plan InitialPlan, binding mediaStackReleaseBinding, config mediaStackConfig) (mediaStackVerifiedInputs, mediaStackRunRequest, error) {
	return openVerifiedMediaStackInputsWithPredecessor(ctx, plan, binding, config, false)
}

// openVerifiedMediaStackInputsWithPredecessor is private to the sealed update
// migration. Ordinary prepared/current/restore convergence always uses the
// wrapper above and therefore retains the current exact identity gate.
func openVerifiedMediaStackInputsWithPredecessor(
	ctx context.Context,
	plan InitialPlan,
	binding mediaStackReleaseBinding,
	config mediaStackConfig,
	allowExactPredecessor bool,
) (mediaStackVerifiedInputs, mediaStackRunRequest, error) {
	if ctx == nil || ctx.Err() != nil || binding.revision == "" || binding.digest == "" {
		return mediaStackVerifiedInputs{}, mediaStackRunRequest{}, ErrUnavailable
	}
	document := plan.Authority.Installation
	releaseRoot := filepath.Join(document.ReleaseRoot, binding.revision)
	source, err := openPublishSourceRoot(releaseRoot)
	if err != nil {
		return mediaStackVerifiedInputs{}, mediaStackRunRequest{}, ErrConflict
	}
	defer unix.Close(source.fd) //nolint:errcheck
	manifestBytes, signature, manifest, err := readPublishEnvelope(ctx, source)
	payloadErr := ValidateReleaseRuntimePayloadManifest(plan, manifest)
	if payloadErr != nil && allowExactPredecessor {
		payloadErr = validateExactMediaStackPredecessorPayload(plan, manifest)
	}
	if err != nil || len(signature) != ed25519.SignatureSize || !validPublishManifestBounds(manifest) ||
		setup.VerifyReleaseManifest(manifest, signature, document.ReleaseTrustKeyID, cloneReleaseTrust(config.publisher.trustKeys)) != nil ||
		payloadErr != nil ||
		validatePublishSourceTree(ctx, source, manifest, manifestBytes, signature) != nil {
		return mediaStackVerifiedInputs{}, mediaStackRunRequest{}, ErrConflict
	}
	digest, err := setup.ReleaseManifestDigest(manifest)
	if err != nil || manifest.Revision != binding.revision || digest != binding.digest || manifest.SchemaMin != binding.schemaMin || manifest.SchemaMax != binding.schemaMax ||
		!config.publisher.verifyTree(ctx, releaseRoot, manifestBytes, signature, manifest) {
		return mediaStackVerifiedInputs{}, mediaStackRunRequest{}, ErrConflict
	}
	entries, ok := mediaStackBuilderEntries(manifest)
	if !ok {
		return mediaStackVerifiedInputs{}, mediaStackRunRequest{}, ErrConflict
	}
	inputs := mediaStackVerifiedInputs{descriptors: make([]*os.File, 0, len(entries))}
	for _, entry := range entries {
		file, openErr := openVerifiedMediaStackInput(ctx, source, entry, config.beforeBuilderHash)
		if openErr != nil {
			inputs.close()
			return mediaStackVerifiedInputs{}, mediaStackRunRequest{}, openErr
		}
		inputs.descriptors = append(inputs.descriptors, file)
	}
	request := mediaStackRunRequest{
		Root:             document.MediaStackRoot,
		BuilderPath:      filepath.Join(releaseRoot, "scripts", "build-media-stack.sh"),
		Jobs:             mediaStackBuildJobs,
		Environment:      mediaStackEnvironment(document.MediaStackRoot),
		WorkingDirectory: "/",
		OutputLimit:      mediaStackOutputLimit,
		descriptors:      append([]*os.File(nil), inputs.descriptors...),
	}
	return inputs, request, nil
}

func mediaStackBuilderEntries(manifest setup.ReleaseManifest) ([]setup.ReleaseFileEntry, bool) {
	required := []struct {
		path string
		mode uint32
	}{
		{path: "scripts/build-media-stack.sh", mode: 0o755},
		{path: "scripts/carlina-vips", mode: 0o755},
		{path: "scripts/carlina-vipsheader", mode: 0o755},
		{path: "scripts/libraw-capabilities.cpp", mode: 0o644},
		{path: "scripts/vipsheader-fields.c", mode: 0o644},
	}
	entries := make([]setup.ReleaseFileEntry, 0, len(required))
	for _, wanted := range required {
		found := false
		for _, entry := range manifest.Files {
			if entry.Path == wanted.path {
				if entry.Mode != wanted.mode || entry.Length <= 0 {
					return nil, false
				}
				entries = append(entries, entry)
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return entries, true
}

func openVerifiedMediaStackInput(ctx context.Context, source publishSourceRoot, entry setup.ReleaseFileEntry, beforeHash func()) (*os.File, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	pathFD, err := openPublishRelative(source.fd, entry.Path)
	if err != nil {
		return nil, ErrConflict
	}
	defer unix.Close(pathFD) //nolint:errcheck
	before, err := publishIdentityForFD(pathFD)
	if err != nil || before.kind != unix.S_IFREG || before.mountID != source.mountID || before.mode != entry.Mode || before.size != entry.Length {
		return nil, ErrConflict
	}
	var beforeStat unix.Stat_t
	if unix.Fstat(pathFD, &beforeStat) != nil {
		return nil, ErrUnavailable
	}
	readFD, err := unix.Open("/proc/self/fd/"+strconv.Itoa(pathFD), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrUnavailable
	}
	file := os.NewFile(uintptr(readFD), "carlina-release-media-input")
	if file == nil {
		_ = unix.Close(readFD)
		return nil, ErrUnavailable
	}
	var opened unix.Stat_t
	if unix.Fstat(readFD, &opened) != nil || !sameFileVersion(beforeStat, opened) {
		_ = file.Close()
		return nil, ErrUnavailable
	}
	if beforeHash != nil {
		beforeHash()
	}
	hash := sha256.New()
	if _, err := file.Seek(0, 0); err != nil {
		_ = file.Close()
		return nil, ErrUnavailable
	}
	if err := hashMediaStackInput(ctx, hash, file, entry.Length); err != nil {
		_ = file.Close()
		return nil, err
	}
	after, err := publishIdentityForFD(pathFD)
	var afterStat unix.Stat_t
	if err != nil || unix.Fstat(pathFD, &afterStat) != nil || !samePublishIdentity(before, after) || !sameFileVersion(beforeStat, afterStat) || !bytes.Equal(hash.Sum(nil), decodePublishDigest(entry.SHA256)) {
		_ = file.Close()
		return nil, ErrConflict
	}
	currentFD, err := openPublishRelative(source.fd, entry.Path)
	if err != nil {
		_ = file.Close()
		return nil, ErrConflict
	}
	current, currentErr := publishIdentityForFD(currentFD)
	closeErr := unix.Close(currentFD)
	if currentErr != nil || closeErr != nil || !samePublishIdentity(before, current) {
		_ = file.Close()
		return nil, ErrConflict
	}
	if _, err := file.Seek(0, 0); err != nil {
		_ = file.Close()
		return nil, ErrUnavailable
	}
	return file, nil
}

func hashMediaStackInput(ctx context.Context, hash io.Writer, file *os.File, expected int64) error {
	if ctx == nil || ctx.Err() != nil || hash == nil || file == nil || expected <= 0 {
		return ErrUnavailable
	}
	buffer := make([]byte, 32<<10)
	var copied int64
	for copied < expected {
		if ctx.Err() != nil {
			return ErrUnavailable
		}
		limit := int64(len(buffer))
		if remaining := expected - copied; remaining < limit {
			limit = remaining
		}
		count, readErr := file.Read(buffer[:limit])
		if count > 0 {
			written, writeErr := hash.Write(buffer[:count])
			if writeErr != nil || written != count {
				return ErrUnavailable
			}
			copied += int64(count)
		}
		if readErr != nil && !(readErr == io.EOF && copied == expected) {
			return ErrConflict
		}
		if count == 0 {
			return ErrConflict
		}
	}
	var extra [1]byte
	if count, readErr := file.Read(extra[:]); readErr != io.EOF || count != 0 {
		return ErrConflict
	}
	return nil
}

func mediaStackEnvironment(root string) []string {
	return []string{
		"LC_ALL=C",
		"LANG=C",
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
		"CARLINA_MEDIA_STACK_EXEC_ROOT=" + root,
		"CARLINA_MEDIA_STACK_JOBS=2",
	}
}

type productionMediaStackRunner struct{}

func (productionMediaStackRunner) run(ctx context.Context, request mediaStackRunRequest) (mediaStackBuildObservation, error) {
	code, err := runMediaStackProcess(ctx, request)
	if err != nil {
		return 0, err
	}
	switch code {
	case mediaStackExitCreated:
		return mediaStackBuildCreated, nil
	case mediaStackExitUnchanged:
		return mediaStackBuildUnchanged, nil
	case mediaStackExitBuildConflict:
		return mediaStackBuildConflict, nil
	default:
		return 0, ErrUnavailable
	}
}

func (productionMediaStackRunner) verify(ctx context.Context, request mediaStackRunRequest) (mediaStackObservation, error) {
	code, err := runMediaStackProcess(ctx, request, "--verify")
	if err != nil {
		return 0, err
	}
	switch code {
	case mediaStackExitExact:
		return mediaStackExact, nil
	case mediaStackExitAbsent:
		return mediaStackAbsent, nil
	case mediaStackExitConflict:
		return mediaStackConflict, nil
	default:
		return 0, ErrUnavailable
	}
}

const (
	mediaStackExitCreated       = 0
	mediaStackExitUnchanged     = 10
	mediaStackExitExact         = 0
	mediaStackExitAbsent        = 11
	mediaStackExitConflict      = 12
	mediaStackExitBuildConflict = 13
)

func runMediaStackProcess(ctx context.Context, request mediaStackRunRequest, args ...string) (int, error) {
	if ctx == nil || ctx.Err() != nil || request.BuilderPath == "" || !filepath.IsAbs(request.BuilderPath) || filepath.Clean(request.BuilderPath) != request.BuilderPath ||
		request.Root == "" || request.Jobs != mediaStackBuildJobs || request.WorkingDirectory != "/" || request.OutputLimit != mediaStackOutputLimit ||
		!equalStringSlices(request.Environment, mediaStackEnvironment(request.Root)) || len(request.descriptors) != 5 || !validMediaStackProcessArgs(args) {
		return 0, ErrUnavailable
	}
	for _, descriptor := range request.descriptors {
		if descriptor == nil {
			return 0, ErrUnavailable
		}
		if _, err := descriptor.Stat(); err != nil {
			return 0, ErrUnavailable
		}
	}
	// A build may leave compiler, downloader, or shell descendants running.
	// CommandContext kills only its direct child and would bypass the builder's
	// EXIT cleanup trap. Put the fixed shell and every descendant in a separate
	// process group so every local abort terminates that whole group before the
	// direct child is reaped.
	command := exec.Command("/bin/bash", append([]string{request.BuilderPath}, args...)...)
	command.Dir = request.WorkingDirectory
	command.Env = append([]string(nil), request.Environment...)
	outputExceeded := make(chan struct{}, 1)
	output := &mediaStackBoundedOutput{limit: request.OutputLimit, exceededSignal: outputExceeded}
	command.Stdout = output
	command.Stderr = output
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return 0, ErrUnavailable
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	select {
	case err := <-done:
		return mediaStackProcessDone(ctx, output, command, err)
	case <-outputExceeded:
		terminateMediaStackProcessGroup(command)
		<-done
		return 0, ErrUnavailable
	case <-ctx.Done():
		terminateMediaStackProcessGroup(command)
		<-done
		return 0, ErrUnavailable
	}
}

// mediaStackProcessDone is kept separate so the completed-child path cannot
// accidentally return after an already-observed cancellation/output cap while
// background descendants still retain the process group.
func mediaStackProcessDone(ctx context.Context, output *mediaStackBoundedOutput, command *exec.Cmd, err error) (int, error) {
	if ctx == nil || output == nil || ctx.Err() != nil || output.exceededOutput() {
		terminateMediaStackProcessGroup(command)
		return 0, ErrUnavailable
	}
	return mediaStackProcessExitCode(err)
}

func mediaStackProcessExitCode(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		return exitError.ExitCode(), nil
	}
	return 0, ErrUnavailable
}

func terminateMediaStackProcessGroup(command *exec.Cmd) {
	if command != nil && command.Process != nil {
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	}
}

func validMediaStackProcessArgs(args []string) bool {
	return len(args) == 0 || (len(args) == 1 && args[0] == "--verify")
}

type mediaStackBoundedOutput struct {
	mu             sync.Mutex
	limit          int
	size           int
	exceeded       bool
	exceededSignal chan<- struct{}
}

func (output *mediaStackBoundedOutput) Write(data []byte) (int, error) {
	output.mu.Lock()
	defer output.mu.Unlock()
	if output.limit <= 0 {
		return 0, errors.New("invalid output limit")
	}
	output.size += len(data)
	if output.size > output.limit {
		if !output.exceeded {
			output.exceeded = true
			if output.exceededSignal != nil {
				select {
				case output.exceededSignal <- struct{}{}:
				default:
				}
			}
		}
		return len(data), errors.New("media stack output limit exceeded")
	}
	return len(data), nil
}

func (output *mediaStackBoundedOutput) exceededOutput() bool {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.exceeded
}

func equalStringSlices(first, second []string) bool {
	if len(first) != len(second) {
		return false
	}
	for index := range first {
		if first[index] != second[index] {
			return false
		}
	}
	return true
}
