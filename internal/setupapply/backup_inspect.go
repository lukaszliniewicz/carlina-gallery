package setupapply

import "context"

// BackupInspection is the path-free projection of one authenticated backup.
// It deliberately excludes key identities, installation identity, release
// digest, database archive details, and original-file names.
type BackupInspection struct {
	BackupID      string
	SchemaVersion uint32
	FileCount     int
	TotalBytes    int64
}

// InspectInstalledBackup authenticates one protected backup against the
// currently installed immutable authority and retained keyring. It performs no
// database, filesystem, release-state, key, source, or service mutation.
func InspectInstalledBackup(ctx context.Context, bundlePath, receiptPath string) (BackupInspection, error) {
	return inspectInstalledBackup(ctx, bundlePath, receiptPath)
}
