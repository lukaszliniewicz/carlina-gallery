//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const (
	keyMaterialFileMode      = 0o600
	keyMaterialBytes         = 32
	emptyPreviousKeyManifest = `{"version":1,"keys":[]}`
)

type keyMaterialTarget struct {
	name          string
	contents      []byte
	key           bool
	exactContents bool
	bearer        bool
}

type keyMaterialConfig struct {
	requireRoot           bool
	isRoot                func() bool
	anchor                string
	parentPath            string
	root                  owner
	identity              identityObserver
	random                io.Reader
	write                 func(*os.File, []byte) error
	syncFile              func(int) error
	syncDir               func(int) error
	renameNoReplace       func(int, string, int, string) error
	temporaryName         func() (string, error)
	loadActiveOnlyKeyring func(string, string, string) error
	productionPaths       bool
}

func convergeKeyMaterial(ctx context.Context, plan InitialPlan) (KeyMaterialResult, error) {
	return convergeKeyMaterialWithConfig(ctx, plan, productionKeyMaterialConfig())
}

// productionKeyMaterialConfig contains the fixed protected key locations and
// Linux descriptor operations used by standalone convergence and the initial
// coordinator. It introduces no caller-controlled key or path input.
func productionKeyMaterialConfig() keyMaterialConfig {
	return keyMaterialConfig{
		requireRoot:           true,
		isRoot:                func() bool { return os.Geteuid() == 0 },
		anchor:                "/",
		parentPath:            initialConfigurationDir,
		root:                  owner{},
		identity:              linuxIdentityObserver{},
		random:                rand.Reader,
		write:                 writeAll,
		syncFile:              unix.Fsync,
		syncDir:               unix.Fsync,
		renameNoReplace:       renameNoReplace,
		temporaryName:         func() (string, error) { return temporaryName(time.Now) },
		loadActiveOnlyKeyring: loadActiveOnlyCredentialKeyring,
		productionPaths:       true,
	}
}

func convergeKeyMaterialWithConfig(ctx context.Context, plan InitialPlan, config keyMaterialConfig) (KeyMaterialResult, error) {
	if err := validateInitialPlan(plan); err != nil {
		return KeyMaterialResult{}, err
	}
	if ctx == nil || ctx.Err() != nil || config.isRoot == nil || config.anchor == "" || config.parentPath == "" ||
		config.identity == nil || config.random == nil || config.write == nil || config.syncFile == nil || config.syncDir == nil ||
		config.renameNoReplace == nil || config.temporaryName == nil || config.loadActiveOnlyKeyring == nil {
		return KeyMaterialResult{}, ErrUnavailable
	}
	if config.requireRoot && !config.isRoot() {
		return KeyMaterialResult{}, ErrUnavailable
	}
	if err := checkConvergeContext(ctx); err != nil {
		return KeyMaterialResult{}, err
	}
	service, err := requireExistingServiceIdentity(config)
	if err != nil {
		return KeyMaterialResult{}, err
	}
	active, previous, parent, err := openKeyMaterialParent(plan, config)
	if err != nil {
		return KeyMaterialResult{}, err
	}
	defer unix.Close(parent)

	activeTarget := keyMaterialTarget{name: filepath.Base(active), key: true}
	previousTarget := keyMaterialTarget{name: filepath.Base(previous), contents: []byte(emptyPreviousKeyManifest)}
	activeExists, err := inspectKeyMaterialTarget(parent, activeTarget, service)
	if err != nil {
		return KeyMaterialResult{}, err
	}
	previousExists, err := inspectKeyMaterialTarget(parent, previousTarget, service)
	if err != nil {
		return KeyMaterialResult{}, err
	}
	if activeExists {
		previousPath := ""
		if previousExists {
			previousPath = previous
		}
		if err := config.loadActiveOnlyKeyring(active, plan.Authority.Installation.ActiveKeyID, previousPath); err != nil {
			return KeyMaterialResult{}, ErrConflict
		}
	}

	if plan.Authority.Installation.LocalAI {
		if err := convergeManagedCPUKey(ctx, plan, parent, service, config); err != nil {
			return KeyMaterialResult{}, err
		}
	}

	// Exact existing files are synced again before they are reported unchanged.
	// This recovers from an interrupted parent-directory fsync without changing
	// file contents, ownership, or modes.
	if activeExists {
		if err := resyncExactKeyMaterialTarget(parent, activeTarget, service, config); err != nil {
			return KeyMaterialResult{}, err
		}
	}
	if previousExists {
		if err := resyncExactKeyMaterialTarget(parent, previousTarget, service, config); err != nil {
			return KeyMaterialResult{}, err
		}
	}

	result := KeyMaterialResult{ActiveKey: StatusUnchanged, PreviousManifest: StatusUnchanged}
	if !activeExists {
		key := make([]byte, keyMaterialBytes)
		defer wipeKeyMaterial(key)
		if _, err := io.ReadFull(config.random, key); err != nil {
			return KeyMaterialResult{}, ErrUnavailable
		}
		activeTarget.contents = key
		status, err := persistKeyMaterialTarget(ctx, parent, activeTarget, service, config)
		if err != nil {
			return KeyMaterialResult{}, err
		}
		result.ActiveKey = status
	}
	if !previousExists {
		status, err := persistKeyMaterialTarget(ctx, parent, previousTarget, service, config)
		if err != nil {
			return KeyMaterialResult{}, err
		}
		result.PreviousManifest = status
	}
	if err := config.loadActiveOnlyKeyring(active, plan.Authority.Installation.ActiveKeyID, previous); err != nil {
		return KeyMaterialResult{}, ErrConflict
	}
	return result, nil
}

func requireExistingServiceIdentity(config keyMaterialConfig) (userObservation, error) {
	observed, err := observeIdentity(convergeConfig{identity: config.identity})
	if err != nil {
		return userObservation{}, err
	}
	if !validExactIdentity(observed) {
		return userObservation{}, ErrConflict
	}
	return observed.User, nil
}

func openKeyMaterialParent(plan InitialPlan, config keyMaterialConfig) (string, string, int, error) {
	document := plan.Authority.Installation
	if config.productionPaths && (config.anchor != "/" || config.parentPath != initialConfigurationDir ||
		document.ActiveKeyFile != initialActiveKeyFile || document.PreviousKeyManifestFile != initialPreviousKeyManifestFile) {
		return "", "", -1, ErrInvalidInput
	}
	if !validKeyMaterialChild(document.ActiveKeyFile, config.parentPath) || !validKeyMaterialChild(document.PreviousKeyManifestFile, config.parentPath) ||
		document.ActiveKeyFile == document.PreviousKeyManifestFile {
		return "", "", -1, ErrInvalidInput
	}
	parent, err := openExistingKeyMaterialParent(config)
	if err != nil {
		return "", "", -1, err
	}
	return document.ActiveKeyFile, document.PreviousKeyManifestFile, parent, nil
}

func validKeyMaterialChild(path, parent string) bool {
	if !validPathWithinAnchor(path, parent) || filepath.Dir(path) != parent {
		return false
	}
	name := filepath.Base(path)
	return name != "." && name != "/" && filepath.Join(parent, name) == path
}

func openExistingKeyMaterialParent(config keyMaterialConfig) (int, error) {
	if !validPathWithinAnchor(config.parentPath, config.anchor) {
		return -1, ErrUnsafe
	}
	anchor, err := unix.Open(config.anchor, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, ErrUnsafe
	}
	if err := checkConvergeAncestor(anchor, config.root); err != nil {
		_ = unix.Close(anchor)
		return -1, err
	}
	relative := strings.TrimPrefix(strings.TrimPrefix(config.parentPath, config.anchor), "/")
	components := strings.Split(relative, "/")
	if len(components) == 0 || components[len(components)-1] == "" {
		_ = unix.Close(anchor)
		return -1, ErrUnsafe
	}
	current := anchor
	for index, component := range components {
		next, openErr := unix.Openat(current, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if openErr != nil {
			_ = unix.Close(current)
			return -1, ErrUnsafe
		}
		if index == len(components)-1 {
			if checkErr := checkExactKeyMaterialParent(next, config.root); checkErr != nil {
				_ = unix.Close(current)
				_ = unix.Close(next)
				return -1, checkErr
			}
		} else if checkErr := checkConvergeAncestor(next, config.root); checkErr != nil {
			_ = unix.Close(current)
			_ = unix.Close(next)
			return -1, checkErr
		}
		_ = unix.Close(current)
		current = next
	}
	return current, nil
}

func checkExactKeyMaterialParent(fd int, root owner) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return ErrUnavailable
	}
	if nodeType(stat.Mode) != unix.S_IFDIR {
		return ErrUnsafe
	}
	if int(stat.Uid) != root.uid || int(stat.Gid) != root.gid || uint32(stat.Mode&0o7777) != configurationDirectoryMode {
		return ErrConflict
	}
	return nil
}

func inspectKeyMaterialTarget(parent int, target keyMaterialTarget, service userObservation) (bool, error) {
	fd, exists, err := openExactKeyMaterialTarget(parent, target, service)
	if err != nil || !exists {
		return exists, err
	}
	if err := unix.Close(fd); err != nil {
		return false, ErrUnavailable
	}
	return true, nil
}

func openExactKeyMaterialTarget(parent int, target keyMaterialTarget, service userObservation) (int, bool, error) {
	fd, err := unix.Openat(parent, target.name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return -1, false, nil
		}
		return -1, false, ErrUnsafe
	}
	if err := checkExactKeyMaterialFile(fd, target, service); err != nil {
		_ = unix.Close(fd)
		return -1, false, err
	}
	if target.bearer {
		var before unix.Stat_t
		if unix.Fstat(fd, &before) != nil {
			_ = unix.Close(fd)
			return -1, false, ErrUnavailable
		}
		contents, readErr := readExactFD(fd, int(before.Size))
		valid := readErr == nil && validManagedCPUKey(contents) && (!target.exactContents || bytes.Equal(contents, target.contents))
		wipeKeyMaterial(contents)
		var after unix.Stat_t
		if !valid || unix.Fstat(fd, &after) != nil || !sameFileVersion(before, after) {
			_ = unix.Close(fd)
			return -1, false, ErrConflict
		}
	} else if !target.key || target.exactContents {
		var before unix.Stat_t
		if err := unix.Fstat(fd, &before); err != nil {
			_ = unix.Close(fd)
			return -1, false, ErrUnavailable
		}
		contents, readErr := readExactFD(fd, len(target.contents))
		matching := readErr == nil && bytes.Equal(contents, target.contents)
		wipeKeyMaterial(contents)
		var after unix.Stat_t
		if !matching || unix.Fstat(fd, &after) != nil || !sameFileVersion(before, after) {
			_ = unix.Close(fd)
			return -1, false, ErrConflict
		}
	}
	return fd, true, nil
}

func checkExactKeyMaterialFile(fd int, target keyMaterialTarget, service userObservation) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return ErrUnavailable
	}
	if nodeType(stat.Mode) != unix.S_IFREG {
		return ErrUnsafe
	}
	expectedSize := int64(keyMaterialBytes)
	if !target.key || target.exactContents {
		expectedSize = int64(len(target.contents))
	}
	if int(stat.Uid) != service.UID || int(stat.Gid) != service.GID || uint32(stat.Mode&0o7777) != keyMaterialFileMode || (!target.bearer && stat.Size != expectedSize) || (target.bearer && (stat.Size < 48 || stat.Size > 512 || (target.exactContents && stat.Size != int64(len(target.contents))))) {
		return ErrConflict
	}
	return nil
}

func resyncExactKeyMaterialTarget(parent int, target keyMaterialTarget, service userObservation, config keyMaterialConfig) error {
	fd, exists, err := openExactKeyMaterialTarget(parent, target, service)
	if err != nil || !exists {
		if err == nil {
			return ErrConflict
		}
		return err
	}
	if err := config.syncFile(fd); err != nil {
		_ = unix.Close(fd)
		return ErrUnavailable
	}
	if err := unix.Close(fd); err != nil {
		return ErrUnavailable
	}
	if err := config.syncDir(parent); err != nil {
		return ErrUnavailable
	}
	return nil
}

func persistKeyMaterialTarget(ctx context.Context, parent int, target keyMaterialTarget, service userObservation, config keyMaterialConfig) (Status, error) {
	if err := checkConvergeContext(ctx); err != nil {
		return "", err
	}
	temporary, err := config.temporaryName()
	if err != nil || temporary == "" || temporary == "." || temporary == ".." ||
		filepath.Base(temporary) != temporary || temporary == target.name {
		return "", ErrUnavailable
	}
	fd, err := unix.Openat(parent, temporary, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, keyMaterialFileMode)
	if err != nil {
		return "", ErrUnavailable
	}
	file := os.NewFile(uintptr(fd), "carlina-key-material")
	if file == nil {
		_ = unix.Close(fd)
		return "", ErrUnavailable
	}
	published := false
	defer func() {
		if !published {
			_ = unix.Unlinkat(parent, temporary, 0)
		}
	}()
	if err := unix.Fchmod(fd, keyMaterialFileMode); err != nil {
		_ = file.Close()
		return "", ErrUnavailable
	}
	if err := unix.Fchown(fd, service.UID, service.GID); err != nil {
		_ = file.Close()
		return "", ErrUnavailable
	}
	if err := checkConvergeContext(ctx); err != nil {
		_ = file.Close()
		return "", err
	}
	if err := config.write(file, target.contents); err != nil {
		_ = file.Close()
		return "", ErrUnavailable
	}
	if err := checkConvergeContext(ctx); err != nil {
		_ = file.Close()
		return "", err
	}
	if err := config.syncFile(fd); err != nil {
		_ = file.Close()
		return "", ErrUnavailable
	}
	if err := checkExactKeyMaterialFile(fd, target, service); err != nil {
		_ = file.Close()
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", ErrUnavailable
	}
	if err := config.renameNoReplace(parent, temporary, parent, target.name); err != nil {
		if errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
			fd, exists, inspectErr := openExactKeyMaterialTarget(parent, target, service)
			if inspectErr != nil || !exists {
				if inspectErr == nil {
					inspectErr = ErrConflict
				}
				return "", inspectErr
			}
			if closeErr := unix.Close(fd); closeErr != nil {
				return "", ErrUnavailable
			}
			if err := resyncExactKeyMaterialTarget(parent, target, service, config); err != nil {
				return "", err
			}
			return StatusUnchanged, nil
		}
		return "", ErrUnavailable
	}
	published = true
	if err := config.syncDir(parent); err != nil {
		return "", ErrUnavailable
	}
	return StatusCreated, nil
}

func loadActiveOnlyCredentialKeyring(activePath, activeID, previousPath string) error {
	keyring, err := identity.LoadCredentialKeyring(activePath, activeID, previousPath)
	if err != nil || keyring == nil || keyring.ActiveKeyID() != activeID || !keyring.ContainsKey(activeID) || len(keyring.PreviousKeyIDs()) != 0 {
		return errors.New("credential keyring unavailable")
	}
	return nil
}

func wipeKeyMaterial(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

// convergeManagedCPUKey never regenerates a token after release publication.
// A missing advanced token would otherwise diverge from the encrypted profile.
func convergeManagedCPUKey(ctx context.Context, plan InitialPlan, parent int, service userObservation, config keyMaterialConfig) error {
	target := keyMaterialTarget{name: filepath.Base(setup.ManagedCPUKeyFile), bearer: true}
	exists, err := inspectKeyMaterialTarget(parent, target, service)
	if err != nil {
		return err
	}
	if exists {
		return resyncExactKeyMaterialTarget(parent, target, service, config)
	}
	_, _, state, err := readPublishState(plan.Authority.Installation.ReleaseStateFile, releasePublisherConfig{anchor: config.anchor, root: config.root})
	if err != nil || state.Generation != 0 || state.Current != nil || state.Previous != nil || state.Candidate != nil {
		return ErrConflict
	}
	random := make([]byte, 32)
	defer wipeKeyMaterial(random)
	if _, err := io.ReadFull(config.random, random); err != nil {
		return ErrUnavailable
	}
	token := make([]byte, hex.EncodedLen(len(random)))
	defer wipeKeyMaterial(token)
	hex.Encode(token, random)
	target.contents = token
	_, err = persistKeyMaterialTarget(ctx, parent, target, service, config)
	return err
}

func validManagedCPUKey(token []byte) bool {
	if len(token) < 48 || len(token) > 512 {
		return false
	}
	for _, value := range token {
		if value < 0x21 || value > 0x7e {
			return false
		}
	}
	return true
}
