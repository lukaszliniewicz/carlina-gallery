package setupapply

import "context"

// BootstrapCleanRestoreAuthority establishes only the durable authority,
// service-owned credential keyring, and fixed service/data topology needed by
// a later clean-host recovery coordinator. It deliberately does not restore a
// release state, database, managed originals, runtime files, services, or a
// release tree.
//
// The three supplied paths are authenticated with the same protocol-2
// receipt-first admission used by AuthenticateCleanRestoreBundle. Linux/WSL
// requires root and holds the one fixed setup lock for all mutations; other
// platforms fail closed.
func BootstrapCleanRestoreAuthority(ctx context.Context, bundlePath, receiptPath, releaseDirectory string) error {
	return bootstrapCleanRestoreAuthorityProduction(ctx, bundlePath, receiptPath, releaseDirectory)
}
