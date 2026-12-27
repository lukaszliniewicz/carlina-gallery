//go:build integration

package source

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// NewIntegrationNextcloudPublication returns a publication for tests of other
// packages. Publish calls the function in the transaction of the caller.
func NewIntegrationNextcloudPublication(publish func(context.Context, pgx.Tx) error) NextcloudPublication {
	return NextcloudPublication{binding: integrationNextcloudPublication{publish: publish}}
}

type integrationNextcloudPublication struct {
	publish func(context.Context, pgx.Tx) error
}

func (publication integrationNextcloudPublication) DAV() davClient { return nil }

func (publication integrationNextcloudPublication) Publish(ctx context.Context, tx pgx.Tx) error {
	if publication.publish == nil {
		return nil
	}
	return publication.publish(ctx, tx)
}
