//go:build integration

package source

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// NewIntegrationOriginPublication constructs an opaque origin publication
// capability for integration tests. It deliberately carries no DAV client,
// origin, credential, or serializable authority data; the supplied callback
// is the only observable behavior and runs in the caller-owned transaction.
//
// This helper is available only to integration builds. Production code must
// obtain OriginPublication exclusively from an exact bound remote operation.
func NewIntegrationOriginPublication(publish func(context.Context, pgx.Tx) error) OriginPublication {
	return OriginPublication{binding: integrationOriginPublication{publish: publish}}
}

type integrationOriginPublication struct {
	publish func(context.Context, pgx.Tx) error
}

func (publication integrationOriginPublication) DAV() davClient { return nil }

func (publication integrationOriginPublication) Publish(ctx context.Context, tx pgx.Tx) error {
	if publication.publish == nil {
		return nil
	}
	return publication.publish(ctx, tx)
}
