//go:build integration

package source

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// NewIntegrationNextcloudPublication returns a publication for tests of other
// packages. Publish calls the function in the transaction of the caller.
func NewIntegrationNextcloudPublication(publish func(context.Context, pgx.Tx) error) NextcloudPublication {
	return NextcloudPublication{binding: integrationNextcloudPublication{publish: publish}}
}

// NewIntegrationCoordinator returns a coordinator for tests of other packages.
// The client stands for Nextcloud.
func NewIntegrationCoordinator(repository *Repository, credentials credentialLoader, client davClient) (*Coordinator, error) {
	return newCoordinatorWithBinder(repository, credentials, integrationNextcloudBinder{client}, CoordinatorOptions{})
}

type integrationNextcloudBinder struct{ client davClient }

func (binder integrationNextcloudBinder) Bind(context.Context, identity.ConnectorCredential) (nextcloudBinding, error) {
	return integrationNextcloudPublication{client: binder.client}, nil
}

type integrationNextcloudPublication struct {
	client  davClient
	publish func(context.Context, pgx.Tx) error
}

func (publication integrationNextcloudPublication) DAV() davClient { return publication.client }

func (publication integrationNextcloudPublication) Publish(ctx context.Context, tx pgx.Tx) error {
	if publication.publish == nil {
		return nil
	}
	return publication.publish(ctx, tx)
}
