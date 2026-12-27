package nextcloud

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

const originGateClientCapacity = 64

// ErrOriginUnavailable is deliberately closed: callers must not learn a
// configured host, network policy, authority generation, or address from a
// rejected remote operation.
var ErrOriginUnavailable = errors.New("nextcloud origin is unavailable")

// OriginBinding is the only way a cut-over call site obtains a strict
// Nextcloud client. Fence must be passed to Publish after remote I/O and before
// its database effects are committed.
type OriginBinding struct {
	Client *Client
	Fence  nextcloudorigin.Fence
	gate   *OriginGate
}

// Publish revalidates the exact authority observed before the remote request.
// The caller owns transaction lifetime: OriginGate never keeps a database
// transaction open while a request, DNS lookup, TLS handshake, or DAV stream
// is in progress.
func (binding *OriginBinding) Publish(ctx context.Context, transaction pgx.Tx) error {
	if binding == nil || binding.gate == nil || transaction == nil {
		return ErrOriginUnavailable
	}
	if err := binding.gate.revalidate(ctx, transaction, binding.Fence); err != nil {
		// A cancelled transaction keeps its cause, so that it can run again.
		if database.IsTransactionConflict(err) {
			return fmt.Errorf("%w: %w", ErrOriginUnavailable, err)
		}
		return ErrOriginUnavailable
	}
	return nil
}

type originFenceResolver func(context.Context, *pgxpool.Pool, string) (nextcloudorigin.Fence, error)
type originFenceRevalidator func(context.Context, pgx.Tx, nextcloudorigin.Fence) error
type originGateClientFactory func(nextcloudorigin.Fence, time.Duration, boundClientOptions) (*Client, error)

type originGateEntry struct {
	fence  nextcloudorigin.Fence
	client *Client
}

// OriginGate is a process-local, credential-free pool of strict transports.
// It caches only clients and their idle sockets; it never caches media bytes,
// DNS results, credentials, or remote responses.
type OriginGate struct {
	pool                    *pgxpool.Pool
	timeout                 time.Duration
	defaultOriginRevisionID string
	resolve                 originFenceResolver
	revalidate              originFenceRevalidator
	makeClient              originGateClientFactory
	boundOptions            boundClientOptions // package-private test seams only

	mu                 sync.Mutex
	closed             bool
	entries            map[nextcloudorigin.Fence]*list.Element
	lru                *list.List
	globalAuthoritySet bool
	globalGeneration   int64
	globalID           string
	globalDigest       string
}

// NewOriginGate creates the one authority-bound client source for the runtime
// cut-over. defaultOriginRevisionID is optional; when supplied, BindDefault
// uses exactly that durable schema-16 bootstrap revision and never discovers a
// replacement by origin, account, or current installation state.
func NewOriginGate(pool *pgxpool.Pool, timeout time.Duration, defaultOriginRevisionID string) (*OriginGate, error) {
	if pool == nil || timeout < time.Second || timeout > 2*time.Minute {
		return nil, ErrOriginUnavailable
	}
	return newOriginGate(pool, timeout, defaultOriginRevisionID, originGateOptions{})
}

type originGateOptions struct {
	resolve      originFenceResolver
	revalidate   originFenceRevalidator
	makeClient   originGateClientFactory
	boundOptions boundClientOptions
}

func newOriginGate(pool *pgxpool.Pool, timeout time.Duration, defaultOriginRevisionID string, options originGateOptions) (*OriginGate, error) {
	if timeout < time.Second || timeout > 2*time.Minute {
		return nil, ErrOriginUnavailable
	}
	if options.resolve == nil {
		options.resolve = nextcloudorigin.ResolvePinned
	}
	if options.revalidate == nil {
		options.revalidate = nextcloudorigin.Revalidate
	}
	if options.makeClient == nil {
		options.makeClient = func(fence nextcloudorigin.Fence, requestTimeout time.Duration, clientOptions boundClientOptions) (*Client, error) {
			return newBoundClient(fence.CanonicalOrigin, fence.NetworkPolicy, requestTimeout, clientOptions)
		}
	}
	return &OriginGate{
		pool:                    pool,
		timeout:                 timeout,
		defaultOriginRevisionID: defaultOriginRevisionID,
		resolve:                 options.resolve,
		revalidate:              options.revalidate,
		makeClient:              options.makeClient,
		boundOptions:            options.boundOptions,
		entries:                 make(map[nextcloudorigin.Fence]*list.Element),
		lru:                     list.New(),
	}, nil
}

// BindDefault permits only an explicit immutable bootstrap revision supplied
// by the installation wiring. There is intentionally no default-by-host or
// default-by-current-authority fallback.
func (gate *OriginGate) BindDefault(ctx context.Context) (*OriginBinding, error) {
	if gate == nil || gate.defaultOriginRevisionID == "" {
		return nil, ErrOriginUnavailable
	}
	return gate.BindPinned(ctx, gate.defaultOriginRevisionID)
}

// BindPinned resolves exactly one durable pin before constructing or reusing a
// strict client. ResolvePinned has finished its short read transaction before
// a client is returned; no database transaction spans later network I/O.
func (gate *OriginGate) BindPinned(ctx context.Context, originRevisionID string) (*OriginBinding, error) {
	if gate == nil || ctx == nil || originRevisionID == "" {
		return nil, ErrOriginUnavailable
	}
	fence, err := gate.resolve(ctx, gate.pool, originRevisionID)
	if err != nil {
		return nil, ErrOriginUnavailable
	}
	if err := gate.observe(fence); err != nil {
		return nil, err
	}
	client, err := gate.clientFor(fence)
	if err != nil {
		return nil, err
	}
	return &OriginBinding{Client: client, Fence: fence, gate: gate}, nil
}

func (gate *OriginGate) preflight(ctx context.Context, wanted nextcloudorigin.Fence) error {
	if gate == nil || ctx == nil {
		return ErrOriginUnavailable
	}
	current, err := gate.resolve(ctx, gate.pool, wanted.OriginRevisionID)
	if err != nil {
		return ErrOriginUnavailable
	}
	// Observe before equality comparison so a changed global authority purges
	// stale idle pools even though this particular request is denied.
	if err := gate.observe(current); err != nil {
		return err
	}
	if current != wanted {
		return ErrOriginUnavailable
	}
	return nil
}

func (gate *OriginGate) clientFor(fence nextcloudorigin.Fence) (*Client, error) {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.closed {
		return nil, ErrOriginUnavailable
	}
	if element := gate.entries[fence]; element != nil {
		gate.lru.MoveToFront(element)
		return element.Value.(*originGateEntry).client, nil
	}

	// Construction cannot make network I/O: newBoundClient only creates a
	// transport. The callback itself performs a fresh preflight per request and
	// per physical dial.
	options := gate.boundOptions
	options.Preflight = func(ctx context.Context) error { return gate.preflight(ctx, fence) }
	client, err := gate.makeClient(fence, gate.timeout, options)
	if err != nil || client == nil {
		return nil, ErrOriginUnavailable
	}
	element := gate.lru.PushFront(&originGateEntry{fence: fence, client: client})
	gate.entries[fence] = element
	for gate.lru.Len() > originGateClientCapacity {
		gate.removeElement(gate.lru.Back())
	}
	return client, nil
}

func (gate *OriginGate) observe(fence nextcloudorigin.Fence) error {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.closed {
		return ErrOriginUnavailable
	}
	if !gate.globalAuthoritySet {
		gate.globalAuthoritySet = true
		gate.globalGeneration = fence.AuthorityGeneration
		gate.globalID = fence.AuthorityGenerationID
		gate.globalDigest = fence.AuthorityDigest
		return nil
	}
	if fence.AuthorityGeneration < gate.globalGeneration {
		// A late resolver result must never rewind this process's authority
		// observation and resurrect a client from an older generation.
		return ErrOriginUnavailable
	}
	if fence.AuthorityGeneration == gate.globalGeneration {
		if gate.globalID == fence.AuthorityGenerationID && gate.globalDigest == fence.AuthorityDigest {
			return nil
		}
		// Equal generation with a different immutable identity/digest is a
		// closed conflict. Drop pooled connections defensively, but retain the
		// established tuple rather than adopting an arbitrary answer.
		gate.clearClientsLocked()
		return ErrOriginUnavailable
	}
	// Authority generations are monotonic. A strictly newer one invalidates
	// every older idle pool before it becomes this process's current tuple.
	gate.clearClientsLocked()
	gate.globalGeneration = fence.AuthorityGeneration
	gate.globalID = fence.AuthorityGenerationID
	gate.globalDigest = fence.AuthorityDigest
	return nil
}

func (gate *OriginGate) clearClientsLocked() {
	if gate == nil {
		return
	}
	for element := gate.lru.Back(); element != nil; {
		previous := element.Prev()
		gate.removeElement(element)
		element = previous
	}
}

func (gate *OriginGate) removeElement(element *list.Element) {
	if element == nil {
		return
	}
	entry, _ := element.Value.(*originGateEntry)
	if entry != nil {
		delete(gate.entries, entry.fence)
		if entry.client != nil && entry.client.httpClient != nil {
			entry.client.httpClient.CloseIdleConnections()
		}
	}
	gate.lru.Remove(element)
}

// Close discards every idle connection immediately. Existing in-flight calls
// are intentionally outside this slice's cancellation guarantee; each later
// publication must still pass Publish's exact fence revalidation.
func (gate *OriginGate) Close() error {
	if gate == nil {
		return nil
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.closed {
		return nil
	}
	gate.closed = true
	gate.clearClientsLocked()
	return nil
}

func (gate *OriginGate) cacheLen() int {
	if gate == nil {
		return 0
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.lru.Len()
}
