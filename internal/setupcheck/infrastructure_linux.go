//go:build linux

package setupcheck

import (
	"context"
	"crypto/sha256"
	"errors"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"github.com/lukaszliniewicz/carlina-gallery/internal/iccprofile"
	"golang.org/x/sys/unix"
)

const (
	dpkgQueryCommand      = "/usr/bin/dpkg-query"
	aptCacheCommand       = "/usr/bin/apt-cache"
	pgLSClustersCommand   = "/usr/bin/pg_lsclusters"
	systemctlCommand      = "/usr/bin/systemctl"
	systemdAnalyzeCommand = "/usr/bin/systemd-analyze"
)

// NewInfrastructureInspector constructs the Linux-only, read-only Ubuntu
// observer. Its runner accepts no caller-selected executable or argument list.
func NewInfrastructureInspector() InfrastructureInspector {
	return InfrastructureInspector{runner: linuxInfrastructureRunner{}, unitFiles: linuxUnitFileObserver{}}
}

type linuxInfrastructureRunner struct{}

func (linuxInfrastructureRunner) run(ctx context.Context, request infrastructureRequest) ([]byte, error) {
	name, args, ok := fixedInfrastructureCommand(request)
	if !ok || ctx == nil {
		return nil, errors.New("unsupported infrastructure request")
	}
	stdout := newInfrastructureBoundedOutput(maxInfrastructureCommandOutput)
	stderr := newInfrastructureBoundedOutput(maxInfrastructureCommandOutput)
	command := exec.CommandContext(ctx, name, args...)
	// Executables are absolute, so PATH is deliberately absent. Locale control
	// keeps the parsers tied to the stable English command shapes below.
	command.Env = []string{"LC_ALL=C", "LANG=C"}
	command.Stdout = stdout
	command.Stderr = stderr
	err := command.Run()
	if ctx.Err() != nil {
		return nil, errors.New("infrastructure command deadline")
	}
	if stdout.Truncated() || stderr.Truncated() {
		return nil, errors.New("infrastructure command output truncated")
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) && expectedDPKGPackageAbsent(request, exitError.ExitCode(), len(stdout.Bytes()) == 0) {
		return nil, errInfrastructurePackageAbsent
	}
	if err != nil {
		return nil, errors.New("infrastructure command failed")
	}
	return stdout.Bytes(), nil
}

func expectedDPKGPackageAbsent(request infrastructureRequest, exitCode int, stdoutEmpty bool) bool {
	return request.kind == infrastructureDPKGQuery && knownInfrastructurePackage(request.packageID) && exitCode == 1 && stdoutEmpty
}

func fixedInfrastructureCommand(request infrastructureRequest) (string, []string, bool) {
	switch request.kind {
	case infrastructureDPKGQuery:
		if !knownInfrastructurePackage(request.packageID) {
			return "", nil, false
		}
		return dpkgQueryCommand, []string{"--show", "--showformat=${db:Status-Status}\\t${Version}\\n", "--", request.packageID}, true
	case infrastructureAPTPackagePolicy:
		if !knownInfrastructurePackage(request.packageID) {
			return "", nil, false
		}
		return aptCacheCommand, []string{"policy", request.packageID}, true
	case infrastructureAPTGlobalPolicy:
		if request.packageID != "" || request.unit != "" || len(request.unitPaths) != 0 {
			return "", nil, false
		}
		return aptCacheCommand, []string{"policy"}, true
	case infrastructurePGClusters:
		if request.packageID != "" || request.unit != "" || len(request.unitPaths) != 0 {
			return "", nil, false
		}
		return pgLSClustersCommand, []string{"--json", "16", "main"}, true
	case infrastructureSystemctlShow:
		if !knownInfrastructureUnit(request.unit) || request.packageID != "" || len(request.unitPaths) != 0 {
			return "", nil, false
		}
		return systemctlCommand, []string{"--no-pager", "show", "--property=LoadState,ActiveState,SubState,UnitFileState,FragmentPath,DropInPaths", request.unit}, true
	case infrastructureSystemdAnalyzeVerify:
		if request.packageID != "" || request.unit != "" || !exactCarlinaUnitPaths(request.unitPaths) {
			return "", nil, false
		}
		args := append([]string{"--recursive-errors=yes", "verify"}, request.unitPaths...)
		return systemdAnalyzeCommand, args, true
	default:
		return "", nil, false
	}
}

// exactCarlinaUnitPaths is a second closed guard around the only request that
// carries trusted authority-derived paths. InspectInfrastructure constructs
// them from a sealed InstallationDocument.UnitDirectory; this guard prevents a
// future in-package caller from turning the runner into a path argument API.
func exactCarlinaUnitPaths(paths []string) bool {
	if len(paths) != len(requiredCarlinaUnits) && len(paths) != len(requiredCarlinaUnits)+2 {
		return false
	}
	directory := filepath.Dir(paths[0])
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return false
	}
	units := append([]string(nil), requiredCarlinaUnits...)
	if len(paths) == len(requiredCarlinaUnits)+2 {
		units = append(units, runtimecontract.ModelUnitName, runtimecontract.EmbeddingWorkerUnitName)
	}
	for index, unit := range units {
		if paths[index] != filepath.Join(directory, unit) {
			return false
		}
	}
	return true
}

func knownInfrastructurePackage(value string) bool {
	for _, packageSpec := range infrastructurePackages {
		if packageSpec.name == value {
			return true
		}
	}
	return false
}

func knownInfrastructureUnit(value string) bool {
	if value == postgresClusterUnit || value == runtimecontract.ModelUnitName || value == runtimecontract.EmbeddingWorkerUnitName {
		return true
	}
	for _, unit := range requiredCarlinaUnits {
		if value == unit {
			return true
		}
	}
	return false
}

type infrastructureBoundedOutput struct {
	mu        sync.Mutex
	data      []byte
	limit     int
	truncated bool
}

func newInfrastructureBoundedOutput(limit int) *infrastructureBoundedOutput {
	return &infrastructureBoundedOutput{data: make([]byte, 0, min(limit, 4096)), limit: limit}
}

func (output *infrastructureBoundedOutput) Write(data []byte) (int, error) {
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

func (output *infrastructureBoundedOutput) Truncated() bool {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.truncated
}

func (output *infrastructureBoundedOutput) Bytes() []byte {
	output.mu.Lock()
	defer output.mu.Unlock()
	return append([]byte(nil), output.data...)
}

type linuxUnitFileObserver struct{}

func (linuxUnitFileObserver) inspectUnitFile(path string) (bool, error) {
	fd, kind, ancestorsSafe, err := openNoFollow(path)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, errUnsafePath) {
			return false, nil
		}
		return false, err
	}
	defer unix.Close(fd)
	if kind != NodeUnknown || !ancestorsSafe {
		return false, nil
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return false, err
	}
	return unitFileMetadataMatches(ancestorsSafe, nodeKind(stat.Mode), int(stat.Uid), int(stat.Gid), uint32(stat.Mode&0o7777)), nil
}

// inspectRuntimeContent reads only a no-follow-opened fixed runtime file. It
// rejects metadata or content changes while reading, so a root checker cannot
// be confused into accepting a replacement between observation and hashing. It
// never opens a FIFO/device for reading.
func (linuxUnitFileObserver) inspectRuntimeContent(path string, expected []byte, mode uint32) (bool, error) {
	fd, kind, ancestorsSafe, err := openNoFollow(path)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, errUnsafePath) {
			return false, nil
		}
		return false, err
	}
	defer unix.Close(fd)
	if kind != NodeUnknown || !ancestorsSafe || (mode != 0o600 && mode != 0o644) || int64(len(expected)) > maxCarlinaRuntimeFileBytes {
		return false, nil
	}
	before, err := treeIdentity(fd)
	if err != nil || before.kind != NodeFile || before.uid != 0 || before.gid != 0 || before.mode != mode || before.inode == 0 || before.size != int64(len(expected)) {
		return false, nil
	}
	readFD, err := openReadDescriptor(fd)
	if err != nil {
		return false, err
	}
	file := os.NewFile(uintptr(readFD), "carlina-runtime")
	if file == nil {
		_ = unix.Close(readFD)
		return false, errors.New("runtime descriptor unavailable")
	}
	hash := sha256.New()
	bytesRead, readErr := io.Copy(hash, io.LimitReader(file, int64(len(expected))+1))
	closeErr := file.Close()
	after, statErr := treeIdentity(fd)
	if readErr != nil || closeErr != nil || statErr != nil || bytesRead != int64(len(expected)) || !sameTreeVersion(before, after) {
		return false, nil
	}
	expectedDigest := sha256.Sum256(expected)
	return string(hash.Sum(nil)) == string(expectedDigest[:]), nil
}

func (linuxUnitFileObserver) inspectSystemICCProfile() (bool, error) {
	return inspectSystemICCProfileCandidates(iccprofile.SystemCandidates())
}

func inspectSystemICCProfileCandidates(candidates []string) (bool, error) {
	for _, candidate := range candidates {
		valid, exists, err := inspectSystemICCProfileCandidate(candidate)
		if err != nil {
			return false, err
		}
		if exists {
			return valid, nil
		}
	}
	return false, nil
}

func inspectSystemICCProfileCandidate(path string) (bool, bool, error) {
	fd, kind, ancestorsSafe, err := openNoFollow(path)
	if err != nil {
		if errors.Is(err, unix.ENOENT) && ancestorsSafe {
			return false, false, nil
		}
		if errors.Is(err, unix.ENOENT) || errors.Is(err, errUnsafePath) {
			return false, true, nil
		}
		return false, true, err
	}
	defer unix.Close(fd)

	before, err := treeIdentity(fd)
	if err != nil {
		return false, true, err
	}
	if !systemICCProfileMetadataMatches(ancestorsSafe, kind, before) {
		return false, true, nil
	}
	if before.size < 0 || before.size > int64(iccprofile.MaxProfileBytes) {
		return false, true, nil
	}

	readFD, err := openReadDescriptor(fd)
	if err != nil {
		return false, true, err
	}
	file := os.NewFile(uintptr(readFD), "carlina-icc-profile")
	if file == nil {
		_ = unix.Close(readFD)
		return false, true, errors.New("ICC profile descriptor unavailable")
	}
	profile, readErr := io.ReadAll(io.LimitReader(file, int64(iccprofile.MaxProfileBytes)+1))
	closeErr := file.Close()
	after, statErr := treeIdentity(fd)
	if readErr != nil {
		return false, true, readErr
	}
	if closeErr != nil {
		return false, true, closeErr
	}
	if statErr != nil {
		return false, true, statErr
	}
	if !sameTreeVersion(before, after) {
		return false, true, nil
	}
	if len(profile) > iccprofile.MaxProfileBytes {
		return false, true, nil
	}
	if _, err := iccprofile.Validate(profile); err != nil {
		return false, true, nil
	}
	return true, true, nil
}

func systemICCProfileMetadataMatches(ancestorsSafe bool, kind NodeKind, identity treeFileIdentity) bool {
	return ancestorsSafe && kind == NodeUnknown && identity.kind == NodeFile && identity.uid == 0 && identity.gid == 0 && identity.mode == 0o644
}

func unitFileMetadataMatches(ancestorsSafe bool, kind NodeKind, uid, gid int, mode uint32) bool {
	return ancestorsSafe && kind == NodeFile && uid == 0 && gid == 0 && mode == 0o644
}
