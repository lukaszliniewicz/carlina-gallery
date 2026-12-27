//go:build linux

package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
	"golang.org/x/sys/unix"
)

const (
	setupDatabaseInitializeAuthorityPath                 = "/etc/carlina-gallery/setup.json"
	setupDatabaseInitializeAuthorityFD                   = 3
	setupDatabaseInitializeCandidateFD                   = 4
	setupDatabaseInitializeCandidateExecutablePath       = "/proc/self/fd/4"
	maxSetupDatabaseInitializeAuthorityBytes       int64 = 256 << 10
	setupDatabaseInitializeAuthorityMode                 = 0o600
)

type setupDatabaseInitializeAuthorityOwner struct {
	uid int
	gid int
}

type setupDatabaseInitializeAuthorityIdentity struct {
	mode      uint32
	uid       int
	gid       int
	device    uint64
	inode     uint64
	size      int64
	mtimeSec  int64
	mtimeNsec int64
	ctimeSec  int64
	ctimeNsec int64
}

type linuxSetupDatabaseInitializeRunner struct {
	identity   func() (setupProcessIdentity, bool)
	authority  func(setup.InstallationDocument) (*os.File, bool)
	runChild   func(context.Context, setupProcessIdentity, *os.File, *os.File, setupapply.ReleaseDatabaseSchemaPolicy) ([]byte, error)
	diagnostic *setupDatabaseInitializeDiagnosticState
}

func newSetupDatabaseInitializeRunner() setupDatabaseInitializeRunner {
	return linuxSetupDatabaseInitializeRunner{
		identity:   lookupSetupDatabaseServiceIdentity,
		authority:  openSetupDatabaseInitializeAuthority,
		runChild:   runSetupDatabaseInitializeChild,
		diagnostic: &setupDatabaseInitializeDiagnosticState{},
	}
}

func (runner linuxSetupDatabaseInitializeRunner) setupDatabaseInitializeDiagnostic() (setupDatabaseInitializeDiagnostic, bool) {
	return runner.diagnostic.snapshot()
}

func (runner linuxSetupDatabaseInitializeRunner) InitializeReleaseDatabase(
	ctx context.Context,
	document setup.InstallationDocument,
	candidate *os.File,
	policy setupapply.ReleaseDatabaseSchemaPolicy,
) (setupapply.ReleaseDatabaseResult, error) {
	runner.diagnostic.reset()
	if ctx == nil || ctx.Err() != nil || runner.identity == nil || runner.authority == nil || runner.runChild == nil || candidate == nil ||
		!validSetupDatabaseInitializeDocument(document) || !policy.Valid() {
		return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
	}
	identity, ok := runner.identity()
	if !ok || identity.uid == 0 || identity.gid == 0 {
		return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
	}
	authority, authorityOK := runner.authority(document)
	if !authorityOK || authority == nil {
		return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
	}
	defer authority.Close() //nolint:errcheck
	childContext, cancel := context.WithTimeout(ctx, setupDatabaseInitializeTimeout)
	defer cancel()
	output, err := runner.runChild(childContext, identity, authority, candidate, policy)
	if err != nil {
		runner.diagnostic.set(setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointLaunchProtocol})
		return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
	}
	dto, ok := decodeSetupDatabaseInitializeDTO(output)
	if !ok {
		runner.diagnostic.set(setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointLaunchProtocol})
		return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
	}
	if dto.Status == setupDatabaseInitializeStatusFailed {
		runner.diagnostic.set(setupDatabaseInitializeDiagnostic{Checkpoint: dto.Checkpoint, MigrationVersion: dto.MigrationVersion, HasMigration: dto.MigrationVersion != 0})
		return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
	}
	// A forward-expanded policy requires the v2 child-policy contract.  The
	// historical v3 success form has no way to demonstrate that capability, so
	// retain it only for legacy/intersection-bound execution.
	wireVersion, versionOK := setupDatabaseInitializeWireVersion(output)
	if !versionOK || (policy.ForwardAware && wireVersion != setupDatabaseInitializeLegacyVersion) {
		runner.diagnostic.set(setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointLaunchProtocol})
		return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
	}
	if !policy.AcceptsCandidateTarget(int64(dto.SchemaVersion)) {
		runner.diagnostic.set(setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointLaunchProtocol})
		return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
	}
	return setupapply.ReleaseDatabaseResult{SchemaVersion: dto.SchemaVersion}, nil
}

func (runner linuxSetupDatabaseInitializeRunner) ProbeReleaseDatabase(
	ctx context.Context,
	document setup.InstallationDocument,
	candidate *os.File,
	policy setupapply.ReleaseDatabaseSchemaPolicy,
) (setupapply.ReleaseDatabaseResult, error) {
	if ctx == nil || ctx.Err() != nil || runner.identity == nil || runner.authority == nil || candidate == nil ||
		!validSetupDatabaseInitializeDocument(document) || !policy.Valid() || !policy.ForwardAware {
		return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
	}
	identity, ok := runner.identity()
	if !ok || identity.uid == 0 || identity.gid == 0 {
		return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
	}
	authority, authorityOK := runner.authority(document)
	if !authorityOK || authority == nil {
		return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
	}
	defer authority.Close() //nolint:errcheck
	childContext, cancel := context.WithTimeout(ctx, setupDatabaseInitializeTimeout)
	defer cancel()
	output, err := runSetupDatabaseForwardProbeChild(childContext, identity, authority, candidate, policy)
	if err != nil {
		return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
	}
	version, ok := decodeSetupDatabaseForwardProbeDTO(output)
	if !ok || !policy.AcceptsForwardResume(int64(version)) {
		return setupapply.ReleaseDatabaseResult{}, errSetupDatabaseInitializeUnavailable
	}
	return setupapply.ReleaseDatabaseResult{SchemaVersion: version}, nil
}

func runSetupDatabaseInitializeChild(ctx context.Context, identity setupProcessIdentity, authority, candidate *os.File, policy setupapply.ReleaseDatabaseSchemaPolicy) ([]byte, error) {
	command, stdout, stderr, err := newSetupDatabaseInitializeCommand(ctx, identity, authority, candidate, policy)
	if err != nil {
		return nil, errSetupDatabaseInitializeUnavailable
	}
	if err := command.Run(); err != nil || ctx.Err() != nil || stdout.Truncated() || stderr.Truncated() {
		return nil, errSetupDatabaseInitializeUnavailable
	}
	return stdout.Bytes(), nil
}

func runSetupDatabaseForwardProbeChild(ctx context.Context, identity setupProcessIdentity, authority, candidate *os.File, policy setupapply.ReleaseDatabaseSchemaPolicy) ([]byte, error) {
	command, stdout, stderr, err := newSetupDatabaseForwardProbeCommand(ctx, identity, authority, candidate, policy)
	if err != nil {
		return nil, errSetupDatabaseInitializeUnavailable
	}
	if err := command.Run(); err != nil || ctx.Err() != nil || stdout.Truncated() || stderr.Truncated() {
		return nil, errSetupDatabaseInitializeUnavailable
	}
	return stdout.Bytes(), nil
}

func newSetupDatabaseInitializeCommand(
	ctx context.Context,
	identity setupProcessIdentity,
	authority *os.File,
	candidate *os.File,
	policy setupapply.ReleaseDatabaseSchemaPolicy,
) (*exec.Cmd, *setupDatabaseInitializeBoundedOutput, *setupDatabaseInitializeBoundedOutput, error) {
	encodedPolicy, policyOK := formatSetupDatabaseInitializeSchemaPolicy(policy)
	if ctx == nil || identity.uid == 0 || identity.gid == 0 || authority == nil || candidate == nil || !policyOK {
		return nil, nil, nil, errSetupDatabaseInitializeUnavailable
	}
	stdout := newSetupDatabaseInitializeBoundedOutput(maxSetupDatabaseInitializeDTO)
	stderr := newSetupDatabaseInitializeBoundedOutput(maxSetupDatabaseInitializeDTO)
	command := exec.CommandContext(ctx, setupDatabaseInitializeCandidateExecutablePath, "setup", "database-initialize")
	command.Dir = "/"
	command.Env = []string{
		"LC_ALL=C",
		"LANG=C",
		setupDatabaseInitializeSchemaPolicyEnv + "=" + encodedPolicy,
	}
	command.ExtraFiles = []*os.File{authority, candidate}
	command.Stdout = stdout
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid: identity.uid, Gid: identity.gid, Groups: []uint32{},
	}}
	return command, stdout, stderr, nil
}

func newSetupDatabaseForwardProbeCommand(
	ctx context.Context,
	identity setupProcessIdentity,
	authority *os.File,
	candidate *os.File,
	policy setupapply.ReleaseDatabaseSchemaPolicy,
) (*exec.Cmd, *setupDatabaseInitializeBoundedOutput, *setupDatabaseInitializeBoundedOutput, error) {
	encodedPolicy, policyOK := formatSetupDatabaseInitializeSchemaPolicy(policy)
	if ctx == nil || identity.uid == 0 || identity.gid == 0 || authority == nil || candidate == nil || !policy.ForwardAware || !policyOK {
		return nil, nil, nil, errSetupDatabaseInitializeUnavailable
	}
	stdout := newSetupDatabaseInitializeBoundedOutput(maxSetupDatabaseInitializeDTO)
	stderr := newSetupDatabaseInitializeBoundedOutput(maxSetupDatabaseInitializeDTO)
	command := exec.CommandContext(ctx, setupDatabaseInitializeCandidateExecutablePath, "setup", "database-forward-probe")
	command.Dir = "/"
	command.Env = []string{"LC_ALL=C", "LANG=C", setupDatabaseInitializeSchemaPolicyEnv + "=" + encodedPolicy}
	command.ExtraFiles = []*os.File{authority, candidate}
	command.Stdout = stdout
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: identity.uid, Gid: identity.gid, Groups: []uint32{}}}
	return command, stdout, stderr, nil
}

func loadSetupDatabaseInitializeCandidate() bool {
	return loadSetupDatabaseInitializeCandidateFromFD(
		setupDatabaseInitializeCandidateFD,
		"/proc/self/exe",
		setupDatabaseInitializeAuthorityOwner{},
	)
}

func loadSetupDatabaseInitializeCandidateFromFD(fd int, executablePath string, owner setupDatabaseInitializeAuthorityOwner) bool {
	if fd < 0 || executablePath == "" {
		return false
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_PATH != 0 {
		return false
	}
	var candidate, executable unix.Stat_t
	if err := unix.Fstat(fd, &candidate); err != nil || !validSetupDatabaseInitializeCandidateIdentity(candidate, owner) ||
		unix.Stat(executablePath, &executable) != nil || !sameSetupDatabaseInitializeUnixFileVersion(candidate, executable) {
		return false
	}
	return true
}

func validSetupDatabaseInitializeCandidateIdentity(stat unix.Stat_t, owner setupDatabaseInitializeAuthorityOwner) bool {
	return uint32(stat.Mode)&unix.S_IFMT == unix.S_IFREG && int(stat.Uid) == owner.uid && int(stat.Gid) == owner.gid &&
		uint32(stat.Mode&0o7777) == 0o755 && stat.Ino != 0 && stat.Size > 0
}

func sameSetupDatabaseInitializeUnixFileVersion(first, second unix.Stat_t) bool {
	return first.Dev == second.Dev && first.Ino == second.Ino && first.Mode == second.Mode && first.Size == second.Size &&
		first.Mtim == second.Mtim && first.Ctim == second.Ctim
}

func openSetupDatabaseInitializeAuthority(document setup.InstallationDocument) (*os.File, bool) {
	expected, err := setup.MarshalInstallationDocument(document)
	if err != nil || !validSetupDatabaseInitializeDocument(document) {
		return nil, false
	}
	return openSetupDatabaseInitializeAuthorityAt(
		setupDatabaseInitializeAuthorityPath,
		setupDatabaseInitializeAuthorityOwner{},
		expected,
	)
}

func openSetupDatabaseInitializeAuthorityAt(
	path string,
	owner setupDatabaseInitializeAuthorityOwner,
	expected []byte,
) (*os.File, bool) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	identity, ok := inspectSetupDatabaseInitializeAuthorityFD(fd)
	if !ok || !validSetupDatabaseInitializeAuthorityIdentity(identity, owner) {
		_ = unix.Close(fd)
		return nil, false
	}
	contents, readOK := readSetupDatabaseInitializeAuthorityFD(fd, maxSetupDatabaseInitializeAuthorityBytes)
	after, afterOK := inspectSetupDatabaseInitializeAuthorityFD(fd)
	if !readOK || !afterOK || !sameSetupDatabaseInitializeAuthorityIdentity(identity, after) || !bytes.Equal(contents, expected) {
		_ = unix.Close(fd)
		return nil, false
	}
	parsed, parseErr := setup.ParseInstallationDocument(contents)
	if parseErr != nil || !validSetupDatabaseInitializeDocument(parsed) {
		_ = unix.Close(fd)
		return nil, false
	}
	if _, err := unix.Seek(fd, 0, io.SeekStart); err != nil {
		_ = unix.Close(fd)
		return nil, false
	}
	file := os.NewFile(uintptr(fd), "carlina-setup-authority")
	if file == nil {
		_ = unix.Close(fd)
		return nil, false
	}
	return file, true
}

func loadSetupDatabaseInitializeAuthority() (setup.InstallationDocument, bool) {
	return loadSetupDatabaseInitializeAuthorityFromFD(
		setupDatabaseInitializeAuthorityFD,
		setupDatabaseInitializeAuthorityPath,
		setupDatabaseInitializeAuthorityOwner{},
	)
}

func loadSetupDatabaseInitializeAuthorityFromFD(
	fd int,
	installedPath string,
	owner setupDatabaseInitializeAuthorityOwner,
) (setup.InstallationDocument, bool) {
	if fd < 0 {
		return setup.InstallationDocument{}, false
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_PATH != 0 {
		return setup.InstallationDocument{}, false
	}
	before, ok := inspectSetupDatabaseInitializeAuthorityFD(fd)
	if !ok || !validSetupDatabaseInitializeAuthorityIdentity(before, owner) {
		return setup.InstallationDocument{}, false
	}
	namedBefore, namedOK := inspectSetupDatabaseInitializeAuthorityPath(installedPath)
	if !namedOK || !sameSetupDatabaseInitializeAuthorityIdentity(before, namedBefore) {
		return setup.InstallationDocument{}, false
	}
	contents, readOK := readSetupDatabaseInitializeAuthorityFD(fd, maxSetupDatabaseInitializeAuthorityBytes)
	after, afterOK := inspectSetupDatabaseInitializeAuthorityFD(fd)
	namedAfter, namedAfterOK := inspectSetupDatabaseInitializeAuthorityPath(installedPath)
	if !readOK || !afterOK || !namedAfterOK || !sameSetupDatabaseInitializeAuthorityIdentity(before, after) ||
		!sameSetupDatabaseInitializeAuthorityIdentity(before, namedAfter) {
		return setup.InstallationDocument{}, false
	}
	document, err := setup.ParseInstallationDocument(contents)
	if err != nil || !validSetupDatabaseInitializeDocument(document) {
		return setup.InstallationDocument{}, false
	}
	return document, true
}

func inspectSetupDatabaseInitializeAuthorityPath(path string) (setupDatabaseInitializeAuthorityIdentity, bool) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return setupDatabaseInitializeAuthorityIdentity{}, false
	}
	defer unix.Close(fd)
	return inspectSetupDatabaseInitializeAuthorityFD(fd)
}

func inspectSetupDatabaseInitializeAuthorityFD(fd int) (setupDatabaseInitializeAuthorityIdentity, bool) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Ino == 0 {
		return setupDatabaseInitializeAuthorityIdentity{}, false
	}
	return setupDatabaseInitializeAuthorityIdentity{
		mode: uint32(stat.Mode), uid: int(stat.Uid), gid: int(stat.Gid), device: uint64(stat.Dev), inode: stat.Ino, size: stat.Size,
		mtimeSec: stat.Mtim.Sec, mtimeNsec: stat.Mtim.Nsec, ctimeSec: stat.Ctim.Sec, ctimeNsec: stat.Ctim.Nsec,
	}, true
}

func validSetupDatabaseInitializeAuthorityIdentity(value setupDatabaseInitializeAuthorityIdentity, owner setupDatabaseInitializeAuthorityOwner) bool {
	return value.mode&unix.S_IFMT == unix.S_IFREG && value.mode&0o7777 == setupDatabaseInitializeAuthorityMode &&
		value.uid == owner.uid && value.gid == owner.gid && value.inode != 0 && value.size >= 0 && value.size <= maxSetupDatabaseInitializeAuthorityBytes
}

func sameSetupDatabaseInitializeAuthorityIdentity(first, second setupDatabaseInitializeAuthorityIdentity) bool {
	return first.mode == second.mode && first.uid == second.uid && first.gid == second.gid && first.device == second.device &&
		first.inode == second.inode && first.size == second.size && first.mtimeSec == second.mtimeSec && first.mtimeNsec == second.mtimeNsec &&
		first.ctimeSec == second.ctimeSec && first.ctimeNsec == second.ctimeNsec
}

func readSetupDatabaseInitializeAuthorityFD(fd int, maximum int64) ([]byte, bool) {
	if maximum < 1 {
		return nil, false
	}
	duplicate, err := unix.Dup(fd)
	if err != nil {
		return nil, false
	}
	file := os.NewFile(uintptr(duplicate), "carlina-setup-authority-read")
	if file == nil {
		_ = unix.Close(duplicate)
		return nil, false
	}
	defer file.Close() //nolint:errcheck
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, false
	}
	contents, err := io.ReadAll(io.LimitReader(file, maximum+1))
	return contents, err == nil && int64(len(contents)) <= maximum
}

type setupDatabaseInitializeBoundedOutput struct {
	mu        sync.Mutex
	data      []byte
	limit     int
	truncated bool
}

func newSetupDatabaseInitializeBoundedOutput(limit int) *setupDatabaseInitializeBoundedOutput {
	if limit < 1 {
		limit = 1
	}
	return &setupDatabaseInitializeBoundedOutput{data: make([]byte, 0, min(limit, 512)), limit: limit}
}

func (output *setupDatabaseInitializeBoundedOutput) Write(data []byte) (int, error) {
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

func (output *setupDatabaseInitializeBoundedOutput) Truncated() bool {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.truncated
}

func (output *setupDatabaseInitializeBoundedOutput) Bytes() []byte {
	output.mu.Lock()
	defer output.mu.Unlock()
	return append([]byte(nil), output.data...)
}
