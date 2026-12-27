//go:build windows

package upload

// Windows does not expose a portable directory fsync primitive. The spool
// still explicitly flushes each file before its no-replace publication.
func syncSpoolDirectory(string) error { return nil }
