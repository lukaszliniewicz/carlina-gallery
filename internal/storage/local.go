// Package storage contains storage contracts and local-store primitives.
package storage

import (
	"fmt"
	"os"
)

// PrepareLocalDirectory creates a private local store directory when needed
// and verifies that the current process can write to it.
func PrepareLocalDirectory(directory string) error {
	if err := os.MkdirAll(directory, 0o750); err != nil {
		return fmt.Errorf("create local store %q: %w", directory, err)
	}
	return ProbeLocalDirectory(directory)
}

// ProbeLocalDirectory verifies that directory is an existing, writable
// directory. The temporary write probe is removed before this function returns.
func ProbeLocalDirectory(directory string) error {
	info, err := os.Stat(directory)
	if err != nil {
		return fmt.Errorf("stat local store %q: %w", directory, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("local store %q is not a directory", directory)
	}

	probe, err := os.CreateTemp(directory, ".carlina-write-probe-*")
	if err != nil {
		return fmt.Errorf("write local store %q: %w", directory, err)
	}
	probeName := probe.Name()
	if err := probe.Close(); err != nil {
		_ = os.Remove(probeName)
		return fmt.Errorf("close local store probe %q: %w", directory, err)
	}
	if err := os.Remove(probeName); err != nil {
		return fmt.Errorf("remove local store probe %q: %w", directory, err)
	}
	return nil
}
