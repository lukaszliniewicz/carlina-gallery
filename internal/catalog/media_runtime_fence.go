package catalog

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// MediaRuntimeFence is a worker-injected, transaction-bound installation
// authority check. Catalog deliberately does not know the runtime package or
// its private snapshot identity; the closure captures those details at worker
// boot. The callback is run before any media publication becomes visible.
type MediaRuntimeFence func(context.Context, pgx.Tx) error

func (repository *Repository) checkMediaRuntime(ctx context.Context, transaction pgx.Tx) error {
	if repository.mediaRuntimeFence == nil {
		return nil
	}
	return repository.mediaRuntimeFence(ctx, transaction)
}
