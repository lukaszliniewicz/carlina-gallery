//go:build linux

package setupapply

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const (
	fixedServiceIdentity = "nc-gallery"
	groupaddCommand      = "/usr/sbin/groupadd"
	useraddCommand       = "/usr/sbin/useradd"
	hostCommandTimeout   = 30 * time.Second
	maxPasswdBytes       = 1 << 20

	dataRootMode   = 0o750
	dataChildMode  = 0o750
	dataBackupMode = 0o700
)

type hostCommand uint8

const (
	hostCommandGroupAdd hostCommand = iota + 1
	hostCommandUserAdd
)

type groupObservation struct {
	Exists bool
	GID    int
}

type userObservation struct {
	Exists bool
	UID    int
	GID    int
	Home   string
	Shell  string
}

type identityObservation struct {
	Group groupObservation
	User  userObservation
}

type identityObserver interface {
	observe() (identityObservation, error)
}

type hostCommandRunner interface {
	run(context.Context, hostCommand) error
}

// convergeConfig is private test injection for the small host boundary. The
// production configuration is deliberately fixed to Linux's root filesystem;
// an alternate anchor exists only to exercise descriptor-relative operations
// without requiring root in tests.
type convergeConfig struct {
	requireRoot bool
	isRoot      func() bool
	anchor      string
	root        owner
	identity    identityObserver
	runner      hostCommandRunner
	syncDir     func(int) error
}

type dataDirectoryContract struct {
	path string
	uid  int
	gid  int
	mode uint32
}

func convergeIdentityAndData(ctx context.Context, plan InitialPlan) (HostResult, error) {
	return convergeIdentityAndDataWithConfig(ctx, plan, productionConvergeConfig())
}

// productionConvergeConfig contains the one fixed Linux host identity/data
// contract used both by the standalone converger and the common-lock initial
// coordinator. It is intentionally not configurable by callers.
func productionConvergeConfig() convergeConfig {
	return convergeConfig{
		requireRoot: true,
		isRoot:      func() bool { return os.Geteuid() == 0 },
		anchor:      "/",
		root:        owner{},
		identity:    linuxIdentityObserver{},
		runner:      linuxHostCommandRunner{},
		syncDir:     unix.Fsync,
	}
}

func convergeIdentityAndDataWithConfig(ctx context.Context, plan InitialPlan, config convergeConfig) (HostResult, error) {
	if err := validateInitialPlan(plan); err != nil {
		return HostResult{}, err
	}
	if ctx == nil || ctx.Err() != nil || config.isRoot == nil || config.anchor == "" || config.identity == nil || config.syncDir == nil {
		return HostResult{}, ErrUnavailable
	}
	if config.requireRoot && !config.isRoot() {
		return HostResult{}, ErrUnavailable
	}
	if err := checkConvergeContext(ctx); err != nil {
		return HostResult{}, err
	}

	groupStatus, userStatus, service, err := convergeServiceIdentity(ctx, config)
	if err != nil {
		return HostResult{}, err
	}
	result, err := convergeDataDirectories(ctx, plan.Authority.Installation, service, config)
	if err != nil {
		return HostResult{}, err
	}
	result.Group = groupStatus
	result.User = userStatus
	return result, nil
}

func checkConvergeContext(ctx context.Context) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	return nil
}

func convergeServiceIdentity(ctx context.Context, config convergeConfig) (Status, Status, userObservation, error) {
	observed, err := observeIdentity(config)
	if err != nil {
		return "", "", userObservation{}, err
	}
	if err := validateExistingIdentity(observed); err != nil {
		return "", "", userObservation{}, err
	}

	groupStatus := StatusUnchanged
	if !observed.Group.Exists {
		if observed.User.Exists {
			return "", "", userObservation{}, ErrConflict
		}
		commandErr := runHostCommand(ctx, config.runner, hostCommandGroupAdd)
		observed, err = observeIdentity(config)
		if err != nil {
			return "", "", userObservation{}, err
		}
		if err := validateExistingIdentity(observed); err != nil {
			return "", "", userObservation{}, err
		}
		if !observed.Group.Exists {
			return "", "", userObservation{}, ErrUnavailable
		}
		if commandErr == nil {
			groupStatus = StatusCreated
		}
	}

	userStatus := StatusUnchanged
	if !observed.User.Exists {
		commandErr := runHostCommand(ctx, config.runner, hostCommandUserAdd)
		observed, err = observeIdentity(config)
		if err != nil {
			return "", "", userObservation{}, err
		}
		if err := validateExistingIdentity(observed); err != nil {
			return "", "", userObservation{}, err
		}
		if !observed.User.Exists {
			return "", "", userObservation{}, ErrUnavailable
		}
		if commandErr == nil {
			userStatus = StatusCreated
		}
	}
	if !validExactIdentity(observed) {
		return "", "", userObservation{}, ErrConflict
	}
	return groupStatus, userStatus, observed.User, nil
}

func observeIdentity(config convergeConfig) (identityObservation, error) {
	observation, err := config.identity.observe()
	if err != nil {
		return identityObservation{}, ErrUnavailable
	}
	return observation, nil
}

// validateExistingIdentity rejects only an observed incompatible account. A
// missing group and missing user are the one creation state; a pre-existing
// user without the fixed group is a conflict before any command is launched.
func validateExistingIdentity(observed identityObservation) error {
	if observed.Group.Exists && observed.Group.GID <= 0 {
		return ErrConflict
	}
	if !observed.User.Exists {
		return nil
	}
	if !observed.Group.Exists || !validExactIdentity(observed) {
		return ErrConflict
	}
	return nil
}

func validExactIdentity(observed identityObservation) bool {
	return observed.Group.Exists && observed.Group.GID > 0 && observed.User.Exists && observed.User.UID > 0 &&
		observed.User.GID > 0 && observed.User.GID == observed.Group.GID && noLoginShell(observed.User.Shell) &&
		noOrdinaryHome(observed.User.Home)
}

func noLoginShell(value string) bool {
	return value == "/usr/sbin/nologin" || value == "/sbin/nologin" || value == "/bin/false"
}

func noOrdinaryHome(value string) bool {
	return value == "" || value == "/nonexistent" || value == "/var/empty"
}

func runHostCommand(ctx context.Context, runner hostCommandRunner, command hostCommand) error {
	if runner == nil || ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	deadline, cancel := context.WithTimeout(ctx, hostCommandTimeout)
	defer cancel()
	if err := runner.run(deadline, command); err != nil || deadline.Err() != nil {
		return ErrUnavailable
	}
	return nil
}

func convergeDataDirectories(ctx context.Context, document setup.InstallationDocument, service userObservation, config convergeConfig) (HostResult, error) {
	if err := checkConvergeContext(ctx); err != nil {
		return HostResult{}, err
	}
	if !exactDataDirectoryPaths(document) {
		return HostResult{}, ErrInvalidInput
	}
	contracts := dataDirectoryContracts(document, service, config.root)
	parent, name, err := openExistingDataRootParent(document.DataRoot, config)
	if err != nil {
		return HostResult{}, err
	}
	defer unix.Close(parent)

	dataRootFD, dataRootStatus, err := convergeDirectory(parent, name, contracts[0], config)
	if err != nil {
		return HostResult{}, err
	}
	defer unix.Close(dataRootFD)
	result := HostResult{DataRoot: dataRootStatus}
	for index, contract := range contracts[1:] {
		if err := checkConvergeContext(ctx); err != nil {
			return HostResult{}, err
		}
		childName := filepath.Base(contract.path)
		fd, status, convergeErr := convergeDirectory(dataRootFD, childName, contract, config)
		if convergeErr != nil {
			return HostResult{}, convergeErr
		}
		if closeErr := unix.Close(fd); closeErr != nil {
			return HostResult{}, ErrUnavailable
		}
		switch index {
		case 0:
			result.ManagedOriginals = status
		case 1:
			result.Derivatives = status
		case 2:
			result.Staging = status
		case 3:
			result.Quarantine = status
		case 4:
			result.Backups = status
		default:
			return HostResult{}, ErrInvalidInput
		}
	}
	return result, nil
}

func exactDataDirectoryPaths(document setup.InstallationDocument) bool {
	return document.ManagedOriginalsRoot == filepath.Join(document.DataRoot, "managed-originals") &&
		document.DerivativesRoot == filepath.Join(document.DataRoot, "derivatives") &&
		document.StagingRoot == filepath.Join(document.DataRoot, "staging") &&
		document.QuarantineRoot == filepath.Join(document.DataRoot, "quarantine") &&
		document.BackupRoot == filepath.Join(document.DataRoot, "backups")
}

func dataDirectoryContracts(document setup.InstallationDocument, service userObservation, root owner) []dataDirectoryContract {
	return []dataDirectoryContract{
		{path: document.DataRoot, uid: root.uid, gid: service.GID, mode: dataRootMode},
		{path: document.ManagedOriginalsRoot, uid: service.UID, gid: service.GID, mode: dataChildMode},
		{path: document.DerivativesRoot, uid: service.UID, gid: service.GID, mode: dataChildMode},
		{path: document.StagingRoot, uid: service.UID, gid: service.GID, mode: dataChildMode},
		{path: document.QuarantineRoot, uid: service.UID, gid: service.GID, mode: dataChildMode},
		{path: document.BackupRoot, uid: root.uid, gid: root.gid, mode: dataBackupMode},
	}
}

func openExistingDataRootParent(dataRoot string, config convergeConfig) (int, string, error) {
	if !validPathWithinAnchor(dataRoot, config.anchor) {
		return -1, "", ErrUnsafe
	}
	anchor, err := unix.Open(config.anchor, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, "", ErrUnsafe
	}
	if err := checkConvergeAncestor(anchor, config.root); err != nil {
		_ = unix.Close(anchor)
		return -1, "", err
	}
	relative := strings.TrimPrefix(strings.TrimPrefix(dataRoot, config.anchor), "/")
	components := strings.Split(relative, "/")
	if len(components) == 0 || components[len(components)-1] == "" {
		_ = unix.Close(anchor)
		return -1, "", ErrUnsafe
	}
	current := anchor
	for _, component := range components[:len(components)-1] {
		next, openErr := unix.Openat(current, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if openErr != nil {
			_ = unix.Close(current)
			return -1, "", ErrUnsafe
		}
		if checkErr := checkConvergeAncestor(next, config.root); checkErr != nil {
			_ = unix.Close(current)
			_ = unix.Close(next)
			return -1, "", checkErr
		}
		_ = unix.Close(current)
		current = next
	}
	return current, components[len(components)-1], nil
}

func checkConvergeAncestor(fd int, root owner) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return ErrUnavailable
	}
	if nodeType(stat.Mode) != unix.S_IFDIR || int(stat.Uid) != root.uid || int(stat.Gid) != root.gid || uint32(stat.Mode&0o022) != 0 {
		return ErrUnsafe
	}
	return nil
}

func convergeDirectory(parent int, name string, contract dataDirectoryContract, config convergeConfig) (int, Status, error) {
	fd, exists, err := openExactDirectoryAt(parent, name, contract)
	if err != nil {
		return -1, "", err
	}
	if exists {
		// An earlier run may have created this exact directory but reported a
		// durability failure. Re-sync both metadata and the parent entry before
		// an idempotent rerun can call it unchanged.
		if err := config.syncDir(fd); err != nil {
			_ = unix.Close(fd)
			return -1, "", ErrUnavailable
		}
		if err := config.syncDir(parent); err != nil {
			_ = unix.Close(fd)
			return -1, "", ErrUnavailable
		}
		return fd, StatusUnchanged, nil
	}
	if err := unix.Mkdirat(parent, name, contract.mode); err != nil {
		if errors.Is(err, unix.EEXIST) {
			fd, exists, reopenErr := openExactDirectoryAt(parent, name, contract)
			if reopenErr != nil {
				return -1, "", reopenErr
			}
			if !exists {
				return -1, "", ErrUnavailable
			}
			if err := config.syncDir(fd); err != nil {
				_ = unix.Close(fd)
				return -1, "", ErrUnavailable
			}
			if err := config.syncDir(parent); err != nil {
				_ = unix.Close(fd)
				return -1, "", ErrUnavailable
			}
			return fd, StatusUnchanged, nil
		}
		return -1, "", ErrUnavailable
	}
	fd, exists, err = openCreatedDirectoryAt(parent, name)
	if err != nil || !exists {
		if err == nil {
			err = ErrUnavailable
		}
		return -1, "", err
	}
	if err := unix.Fchown(fd, contract.uid, contract.gid); err != nil {
		_ = unix.Close(fd)
		return -1, "", ErrUnavailable
	}
	if err := unix.Fchmod(fd, contract.mode); err != nil {
		_ = unix.Close(fd)
		return -1, "", ErrUnavailable
	}
	if err := checkExactDirectory(fd, contract); err != nil {
		_ = unix.Close(fd)
		return -1, "", err
	}
	if err := config.syncDir(fd); err != nil {
		_ = unix.Close(fd)
		return -1, "", ErrUnavailable
	}
	if err := config.syncDir(parent); err != nil {
		_ = unix.Close(fd)
		return -1, "", ErrUnavailable
	}
	return fd, StatusCreated, nil
}

func openExactDirectoryAt(parent int, name string, contract dataDirectoryContract) (int, bool, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return -1, false, nil
		}
		return -1, false, ErrUnsafe
	}
	if err := checkExactDirectory(fd, contract); err != nil {
		_ = unix.Close(fd)
		return -1, false, err
	}
	return fd, true, nil
}

func openCreatedDirectoryAt(parent int, name string) (int, bool, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return -1, false, nil
		}
		return -1, false, ErrUnsafe
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		_ = unix.Close(fd)
		return -1, false, ErrUnavailable
	}
	if nodeType(stat.Mode) != unix.S_IFDIR {
		_ = unix.Close(fd)
		return -1, false, ErrUnsafe
	}
	return fd, true, nil
}

func checkExactDirectory(fd int, contract dataDirectoryContract) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return ErrUnavailable
	}
	if nodeType(stat.Mode) != unix.S_IFDIR {
		return ErrUnsafe
	}
	if int(stat.Uid) != contract.uid || int(stat.Gid) != contract.gid || uint32(stat.Mode&0o7777) != contract.mode {
		return ErrConflict
	}
	return nil
}

type linuxIdentityObserver struct{}

func (linuxIdentityObserver) observe() (identityObservation, error) {
	group, err := observeLinuxServiceGroup()
	if err != nil {
		return identityObservation{}, err
	}
	account, err := observeLinuxServiceUser()
	if err != nil {
		return identityObservation{}, err
	}
	return identityObservation{Group: group, User: account}, nil
}

func observeLinuxServiceGroup() (groupObservation, error) {
	entry, err := user.LookupGroup(fixedServiceIdentity)
	if err != nil {
		var unknown user.UnknownGroupError
		if errors.As(err, &unknown) {
			return groupObservation{}, nil
		}
		return groupObservation{}, err
	}
	gid, err := strconv.Atoi(entry.Gid)
	if err != nil {
		return groupObservation{}, errors.New("invalid group")
	}
	return groupObservation{Exists: true, GID: gid}, nil
}

func observeLinuxServiceUser() (userObservation, error) {
	entry, err := user.Lookup(fixedServiceIdentity)
	if err != nil {
		var unknown user.UnknownUserError
		if errors.As(err, &unknown) {
			return userObservation{}, nil
		}
		return userObservation{}, err
	}
	uid, err := strconv.Atoi(entry.Uid)
	if err != nil {
		return userObservation{}, errors.New("invalid user")
	}
	gid, err := strconv.Atoi(entry.Gid)
	if err != nil {
		return userObservation{}, errors.New("invalid user")
	}
	home, shell, err := serviceHomeAndShell()
	if err != nil {
		return userObservation{}, err
	}
	return userObservation{Exists: true, UID: uid, GID: gid, Home: home, Shell: shell}, nil
}

func serviceHomeAndShell() (string, string, error) {
	fd, err := unix.Open("/etc/passwd", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return "", "", err
	}
	file := os.NewFile(uintptr(fd), "carlina-passwd")
	if file == nil {
		_ = unix.Close(fd)
		return "", "", errors.New("passwd unavailable")
	}
	defer file.Close() //nolint:errcheck
	contents, err := io.ReadAll(io.LimitReader(file, maxPasswdBytes+1))
	if err != nil || len(contents) > maxPasswdBytes {
		return "", "", errors.New("passwd unavailable")
	}
	for _, line := range strings.Split(string(contents), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) == 7 && fields[0] == fixedServiceIdentity {
			return fields[5], fields[6], nil
		}
	}
	return "", "", errors.New("passwd unavailable")
}

type linuxHostCommandRunner struct{}

func (linuxHostCommandRunner) run(ctx context.Context, request hostCommand) error {
	name, args, ok := fixedHostCommand(request)
	if !ok || ctx == nil {
		return errors.New("unsupported host command")
	}
	command := exec.CommandContext(ctx, name, args...)
	command.Env = []string{"LC_ALL=C", "LANG=C"}
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	if err := command.Run(); err != nil || ctx.Err() != nil {
		return errors.New("host command unavailable")
	}
	return nil
}

func fixedHostCommand(request hostCommand) (string, []string, bool) {
	switch request {
	case hostCommandGroupAdd:
		return groupaddCommand, []string{"--system", fixedServiceIdentity}, true
	case hostCommandUserAdd:
		return useraddCommand, []string{"--system", "--gid", fixedServiceIdentity, "--home-dir", "/nonexistent", "--no-create-home", "--shell", "/usr/sbin/nologin", fixedServiceIdentity}, true
	default:
		return "", nil, false
	}
}
