//go:build !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !windows

package storage

import "os"

const mutationGuardSupported = false

func openMutationGuard(string) (*os.File, error)    { return nil, ErrReclamationUnsupported }
func tryMutationGuard(*os.File, bool) (bool, error) { return false, ErrReclamationUnsupported }
func unlockMutationGuard(*os.File)                  {}
