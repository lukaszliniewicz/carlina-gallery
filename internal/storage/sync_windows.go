//go:build windows

package storage

// Windows does not expose portable directory fsync semantics. Object files
// are still explicitly flushed before publication.
func syncDirectory(string) error { return nil }
