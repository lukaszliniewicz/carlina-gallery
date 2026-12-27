package source

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// testDAVBinder is intentionally test-only. Production construction accepts
// only an OriginGate; source tests use this small strict seam to model remote
// outcomes without creating an authority bypass in the runtime package.
type testDAVBinder struct {
	client  davClient
	bind    func(context.Context, identity.ConnectorCredential) error
	publish func(context.Context, pgx.Tx) error
}

func (binder testDAVBinder) Bind(ctx context.Context, credential identity.ConnectorCredential) (nextcloudBinding, error) {
	if binder.bind != nil {
		if err := binder.bind(ctx, credential); err != nil {
			return nil, err
		}
	}
	return testDAVBinding{client: binder.client, publish: binder.publish}, nil
}

type testDAVBinding struct {
	client  davClient
	publish func(context.Context, pgx.Tx) error
}

func (binding testDAVBinding) DAV() davClient { return binding.client }
func (binding testDAVBinding) Publish(ctx context.Context, tx pgx.Tx) error {
	if binding.publish != nil {
		return binding.publish(ctx, tx)
	}
	return nil
}
