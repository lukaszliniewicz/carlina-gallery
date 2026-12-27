package nextcloud

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

// ErrCandidateUnavailable is deliberately closed in the same way as
// ErrOriginUnavailable.  A staged candidate must not reveal whether it was
// missing, changed lifecycle, or rejected by the transport policy.
var ErrCandidateUnavailable = ErrOriginUnavailable

type candidateFenceResolver func(context.Context, *pgxpool.Pool, string) (nextcloudorigin.CandidateFence, error)
type candidateGateClientFactory func(nextcloudorigin.CandidateFence, time.Duration, boundClientOptions) (*Client, error)

// CandidateBinding is a short-lived, credential-free transport for one exact
// staged validation candidate.  It intentionally has no Publish method: the
// remote validation coordinator must publish through nextcloudorigin's local
// validation command after revalidating its candidate in its own transaction.
//
// Callers must close the binding after the validation attempt.  CandidateGate
// does not retain clients or their idle connections.
type CandidateBinding struct {
	Fence nextcloudorigin.CandidateFence

	mu     sync.Mutex
	client *Client
	closed bool
}

// Close discards idle connections owned by this short-lived candidate
// binding.  In-flight requests are not cancelled here; their context remains
// the caller's cancellation boundary.
func (binding *CandidateBinding) Close() error {
	if binding == nil {
		return nil
	}
	binding.mu.Lock()
	if binding.closed {
		binding.mu.Unlock()
		return nil
	}
	binding.closed = true
	client := binding.client
	binding.mu.Unlock()
	if client != nil && client.httpClient != nil {
		client.httpClient.CloseIdleConnections()
	}
	return nil
}

// ServerURL and the protocol methods deliberately forward to the same
// policy-bound Client held by the binding.  Keeping this small surface on the
// binding lets the later coordinator use a candidate transport without
// exposing a raw-client constructor or a publication method.
func (binding *CandidateBinding) ServerURL() string {
	if binding == nil {
		return ""
	}
	binding.mu.Lock()
	defer binding.mu.Unlock()
	if binding.closed || binding.client == nil {
		return ""
	}
	return binding.client.ServerURL()
}

func (binding *CandidateBinding) clientForUse() (*Client, error) {
	if binding == nil {
		return nil, ErrCandidateUnavailable
	}
	binding.mu.Lock()
	defer binding.mu.Unlock()
	if binding.closed || binding.client == nil {
		return nil, ErrCandidateUnavailable
	}
	return binding.client, nil
}

func (binding *CandidateBinding) StartFlow(ctx context.Context) (RemoteFlow, error) {
	client, err := binding.clientForUse()
	if err != nil {
		return RemoteFlow{}, err
	}
	return client.StartFlow(ctx)
}

func (binding *CandidateBinding) Poll(ctx context.Context, pollURL string, pollToken []byte) (Credentials, error) {
	client, err := binding.clientForUse()
	if err != nil {
		return Credentials{}, err
	}
	return client.Poll(ctx, pollURL, pollToken)
}

func (binding *CandidateBinding) VerifyAccount(ctx context.Context, credentials Credentials) (Account, error) {
	client, err := binding.clientForUse()
	if err != nil {
		return Account{}, err
	}
	return client.VerifyAccount(ctx, credentials)
}

func (binding *CandidateBinding) DeleteAppPassword(ctx context.Context, loginName string, appPassword []byte) error {
	client, err := binding.clientForUse()
	if err != nil {
		return err
	}
	return client.DeleteAppPassword(ctx, loginName, appPassword)
}

var _ protocolClient = (*CandidateBinding)(nil)

// CandidateGate constructs a new policy-bound client for exactly one current
// staged CandidateFence.  Unlike OriginGate, it has no cache, default pin,
// authority observation, or publication authority.  It exists only for the
// bounded remote validation attempt between candidate resolution and local
// validation publication.
type CandidateGate struct {
	pool         *pgxpool.Pool
	timeout      time.Duration
	resolve      candidateFenceResolver
	makeClient   candidateGateClientFactory
	boundOptions boundClientOptions // package-private deterministic test seam
}

// candidateGateOptions supplies deterministic seams for focused transport
// tests.  Runtime construction uses ResolveCandidate and newBoundClient.
type candidateGateOptions struct {
	resolve      candidateFenceResolver
	makeClient   candidateGateClientFactory
	boundOptions boundClientOptions
}

// NewCandidateGate creates the short-lived candidate transport source.  The
// pool is required for runtime use; tests may use newCandidateGate with a
// resolver seam and no pool.
func NewCandidateGate(pool *pgxpool.Pool, timeout time.Duration) (*CandidateGate, error) {
	if pool == nil || timeout < time.Second || timeout > 2*time.Minute {
		return nil, ErrCandidateUnavailable
	}
	return newCandidateGate(pool, timeout, candidateGateOptions{})
}

func newCandidateGate(pool *pgxpool.Pool, timeout time.Duration, options candidateGateOptions) (*CandidateGate, error) {
	if timeout < time.Second || timeout > 2*time.Minute {
		return nil, ErrCandidateUnavailable
	}
	if options.resolve == nil {
		options.resolve = nextcloudorigin.ResolveCandidate
	}
	if options.makeClient == nil {
		options.makeClient = func(candidate nextcloudorigin.CandidateFence, requestTimeout time.Duration, clientOptions boundClientOptions) (*Client, error) {
			return newBoundClient(candidate.CanonicalOrigin, candidate.NetworkPolicy, requestTimeout, clientOptions)
		}
	}
	return &CandidateGate{
		pool:         pool,
		timeout:      timeout,
		resolve:      options.resolve,
		makeClient:   options.makeClient,
		boundOptions: options.boundOptions,
	}, nil
}

// Resolve returns the exact currently eligible staged candidate without
// constructing any network transport. Callers still pass the result back to
// Bind, which resolves it again before making a client.
func (gate *CandidateGate) Resolve(ctx context.Context, revisionID string) (nextcloudorigin.CandidateFence, error) {
	if gate == nil || ctx == nil || gate.resolve == nil || revisionID == "" {
		return nextcloudorigin.CandidateFence{}, ErrCandidateUnavailable
	}
	candidate, err := gate.resolve(ctx, gate.pool, revisionID)
	if err != nil || !candidateTransportEligible(candidate) || candidate.OriginRevisionID != revisionID {
		return nextcloudorigin.CandidateFence{}, ErrCandidateUnavailable
	}
	return candidate, nil
}

// Bind resolves the supplied revision afresh and binds only if the resulting
// CandidateFence is byte-for-byte equal to candidate.  This prevents callers
// from turning a copied or stale staged record into a usable transport.
// ResolveCandidate admits only staged, unvalidated or failed-validation
// members; the local eligibility check is repeated here so a test seam or
// future resolver cannot make an active, paused, or validated member usable.
func (gate *CandidateGate) Bind(ctx context.Context, candidate nextcloudorigin.CandidateFence) (*CandidateBinding, error) {
	if gate == nil || ctx == nil || gate.resolve == nil || gate.makeClient == nil || !candidateTransportEligible(candidate) {
		return nil, ErrCandidateUnavailable
	}
	current, err := gate.resolve(ctx, gate.pool, candidate.OriginRevisionID)
	if err != nil || current != candidate || !candidateTransportEligible(current) {
		return nil, ErrCandidateUnavailable
	}
	options := gate.boundOptions
	// newBoundClient installs this callback both around every logical request
	// and inside every physical dial.  Neither path relies on the candidate
	// resolution performed while constructing the binding.
	options.Preflight = func(requestContext context.Context) error {
		return gate.preflight(requestContext, candidate)
	}
	client, err := gate.makeClient(candidate, gate.timeout, options)
	if err != nil || client == nil || client.httpClient == nil {
		return nil, ErrCandidateUnavailable
	}
	return &CandidateBinding{client: client, Fence: candidate}, nil
}

// BindCandidate is a descriptive alias for callers whose code also uses the
// active gate's BindPinned terminology.  It retains exactly the same closed
// candidate-only contract as Bind.
func (gate *CandidateGate) BindCandidate(ctx context.Context, candidate nextcloudorigin.CandidateFence) (*CandidateBinding, error) {
	return gate.Bind(ctx, candidate)
}

func (gate *CandidateGate) preflight(ctx context.Context, wanted nextcloudorigin.CandidateFence) error {
	if gate == nil || ctx == nil || gate.resolve == nil || !candidateTransportEligible(wanted) {
		return ErrCandidateUnavailable
	}
	current, err := gate.resolve(ctx, gate.pool, wanted.OriginRevisionID)
	if err != nil || current != wanted || !candidateTransportEligible(current) {
		return ErrCandidateUnavailable
	}
	return nil
}

func candidateTransportEligible(candidate nextcloudorigin.CandidateFence) bool {
	fence := candidate.Fence
	if fence.State != nextcloudorigin.LifecycleStaged ||
		(fence.ValidationState != nextcloudorigin.ValidationUnvalidated && fence.ValidationState != nextcloudorigin.ValidationFailed) ||
		candidate.OriginRevisionID == "" || candidate.OriginID == "" || candidate.LifecycleRevisionID == "" ||
		candidate.AuthorityGenerationID == "" || candidate.AuthorityGeneration < 1 || candidate.LifecycleGeneration < 1 ||
		candidate.AuthorityDigest == "" || candidate.DefinitionDigest == "" || candidate.CanonicalOrigin == "" ||
		(candidate.NetworkPolicy != nextcloudorigin.NetworkPublic && candidate.NetworkPolicy != nextcloudorigin.NetworkPrivateLAN) {
		return false
	}
	if fence.ValidationState == nextcloudorigin.ValidationUnvalidated {
		return candidate.ValidationID == 0
	}
	return candidate.ValidationID > 0
}
