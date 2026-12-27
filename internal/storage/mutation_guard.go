package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

const mutationGuardName = ".carlina-object-mutations.lock"
const mutationGuardPollInterval = 10 * time.Millisecond

var _ ReclamationGuard = (*LocalStore)(nil)

// WithReclamationGuard holds process-safe exclusive publication exclusion for
// the entire callback. Cancellation only interrupts acquisition; it cannot drop
// an acquired lock while the callback still performs physical effects.
func (store *LocalStore) WithReclamationGuard(ctx context.Context, effect func() error) error {
	if err := store.requireWritable(); err != nil {
		return err
	}
	if effect == nil {
		return fmt.Errorf("reclamation callback must not be nil")
	}
	release, err := store.acquireMutationGuard(ctx, true)
	if err != nil {
		return err
	}
	defer release()
	return effect()
}

func (store *LocalStore) acquireMutationGuard(ctx context.Context, exclusive bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !mutationGuardSupported {
		if exclusive {
			return nil, ErrReclamationUnsupported
		}
		return func() {}, nil
	}
	file, err := openMutationGuard(filepath.Join(store.root, mutationGuardName))
	if err != nil {
		return nil, fmt.Errorf("open storage mutation guard: %w", err)
	}
	locked := false
	defer func() {
		if !locked {
			_ = file.Close()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		acquired, err := tryMutationGuard(file, exclusive)
		if err != nil {
			return nil, fmt.Errorf("lock storage mutation guard: %w", err)
		}
		if acquired {
			// Do not let cancellation racing acquisition publish anything.
			if err := ctx.Err(); err != nil {
				unlockMutationGuard(file)
				return nil, err
			}
			locked = true
			return func() {
				unlockMutationGuard(file)
				_ = file.Close()
			}, nil
		}
		timer := time.NewTimer(mutationGuardPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// validateMutationGuard checks both the opened descriptor and the fixed name.
// The OS opener must reject symlinks before opening their targets and must not
// block on special files. No path ever truncates, removes or replaces the guard.
func validateMutationGuard(file *os.File, name string) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("storage mutation guard is not a regular file")
	}
	named, err := os.Lstat(name)
	if err != nil {
		return err
	}
	if !named.Mode().IsRegular() || !os.SameFile(info, named) {
		return fmt.Errorf("storage mutation guard path changed or is not a regular file")
	}
	permissionMask := os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	if runtime.GOOS == "windows" {
		// Go's Windows Chmod only controls the read-only attribute through the
		// owner-write bit; Unix permission bits do not represent Windows ACLs.
		permissionMask = 0o200
	}
	if info.Mode()&permissionMask != 0o600&permissionMask {
		if err := file.Chmod(0o600); err != nil {
			return fmt.Errorf("protect storage mutation guard: %w", err)
		}
	}
	return nil
}
