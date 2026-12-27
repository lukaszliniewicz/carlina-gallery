package setupapply

import "context"

// CleanRestoreAdmission is the path-free result of authenticating the three
// operator-supplied inputs needed to begin a clean-host recovery. It omits
// authority paths, key IDs, release identity, and original-file names.
//
// Admission is deliberately read-only. A later recovery coordinator must
// retain or repeat the protected checks while it holds its own setup lock.
type CleanRestoreAdmission struct {
	BackupID      string
	SchemaVersion uint32
	FileCount     int
	TotalBytes    int64
}

// AuthenticateCleanRestoreBundle validates a protocol-2 backup bundle, its
// independent recovery receipt, and a separately supplied signed release
// directory for recovery onto a host with no installed authority. It never
// writes setup authority, key material, releases, managed originals, database
// state, or service state.
//
// The receipt is authenticated before candidate backup key material is read.
// The three paths must be absolute, protected, mutually separate, and outside
// all paths the recovered installation would later manage. Non-Linux targets
// fail closed.
func AuthenticateCleanRestoreBundle(ctx context.Context, bundlePath, receiptPath, releaseDirectory string) (CleanRestoreAdmission, error) {
	return authenticateCleanRestoreBundle(ctx, bundlePath, receiptPath, releaseDirectory)
}
