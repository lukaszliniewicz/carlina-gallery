package providers

import "context"

type embeddingEgressAuthorizationKey struct{}

// WithEmbeddingEgressAuthorization carries the exact asset authorization to the
// final HTTP send, after any credential refresh and request construction. The
// callback must release its transaction before returning. Queries and probes
// without an asset authorization retain their existing behavior.
func WithEmbeddingEgressAuthorization(ctx context.Context, authorize func(context.Context) error) context.Context {
	return context.WithValue(ctx, embeddingEgressAuthorizationKey{}, authorize)
}

func authorizeEmbeddingEgress(ctx context.Context) error {
	authorize, _ := ctx.Value(embeddingEgressAuthorizationKey{}).(func(context.Context) error)
	if authorize != nil {
		return authorize(ctx)
	}
	return nil
}
