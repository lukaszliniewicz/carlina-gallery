package nextcloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

func TestOriginGateBindPinnedAndDefaultUseExactPin(t *testing.T) {
	t.Parallel()
	wanted := testOriginFence("00000000-0000-4000-8000-000000000001", 1, "a")
	var got []string
	gate, err := newOriginGate(nil, 5*time.Second, wanted.OriginRevisionID, originGateOptions{
		resolve: func(_ context.Context, _ *pgxpool.Pool, pin string) (nextcloudorigin.Fence, error) {
			got = append(got, pin)
			if pin != wanted.OriginRevisionID {
				return nextcloudorigin.Fence{}, nextcloudorigin.ErrUnavailable
			}
			return wanted, nil
		},
		makeClient: testOriginClientFactory,
	})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := gate.BindDefault(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if binding.Fence != wanted || binding.Client == nil || len(got) != 1 || got[0] != wanted.OriginRevisionID {
		t.Fatalf("default binding = %#v; resolved = %#v", binding, got)
	}
	if _, err := gate.BindPinned(context.Background(), "00000000-0000-4000-8000-000000000002"); !errors.Is(err, ErrOriginUnavailable) {
		t.Fatalf("wrong pin error = %v", err)
	}
	noDefault, err := newOriginGate(nil, 5*time.Second, "", originGateOptions{resolve: func(context.Context, *pgxpool.Pool, string) (nextcloudorigin.Fence, error) { return wanted, nil }, makeClient: testOriginClientFactory})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := noDefault.BindDefault(context.Background()); !errors.Is(err, ErrOriginUnavailable) {
		t.Fatalf("missing default error = %v", err)
	}
}

func TestOriginGateCachesOnlyFullFenceAndPurgesGlobalAuthority(t *testing.T) {
	t.Parallel()
	first := testOriginFence("00000000-0000-4000-8000-000000000011", 1, "a")
	sameRevisionNewLifecycle := first
	sameRevisionNewLifecycle.LifecycleRevisionID = "00000000-0000-4000-8000-000000000012"
	sameRevisionNewLifecycle.LifecycleGeneration = 2
	secondGlobal := testOriginFence("00000000-0000-4000-8000-000000000013", 2, "b")
	var mu sync.Mutex
	current := first
	created := 0
	gate, err := newOriginGate(nil, 5*time.Second, "", originGateOptions{
		resolve: func(_ context.Context, _ *pgxpool.Pool, _ string) (nextcloudorigin.Fence, error) {
			mu.Lock()
			defer mu.Unlock()
			return current, nil
		},
		makeClient: func(nextcloudorigin.Fence, time.Duration, boundClientOptions) (*Client, error) {
			mu.Lock()
			defer mu.Unlock()
			created++
			return &Client{httpClient: &http.Client{}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	one, err := gate.BindPinned(context.Background(), first.OriginRevisionID)
	if err != nil {
		t.Fatal(err)
	}
	again, err := gate.BindPinned(context.Background(), first.OriginRevisionID)
	if err != nil || again.Client != one.Client || gate.cacheLen() != 1 {
		t.Fatalf("same fence did not reuse client: binding=%#v cache=%d err=%v", again, gate.cacheLen(), err)
	}
	mu.Lock()
	current = sameRevisionNewLifecycle
	mu.Unlock()
	changed, err := gate.BindPinned(context.Background(), first.OriginRevisionID)
	if err != nil || changed.Client == one.Client || gate.cacheLen() != 2 {
		t.Fatalf("changed lifecycle reused stale client: binding=%#v cache=%d err=%v", changed, gate.cacheLen(), err)
	}
	mu.Lock()
	current = secondGlobal
	mu.Unlock()
	global, err := gate.BindPinned(context.Background(), secondGlobal.OriginRevisionID)
	if err != nil || global.Client == changed.Client || gate.cacheLen() != 1 {
		t.Fatalf("global change did not purge stale pool: binding=%#v cache=%d err=%v", global, gate.cacheLen(), err)
	}
	mu.Lock()
	defer mu.Unlock()
	if created != 3 {
		t.Fatalf("client factory calls = %d, want 3", created)
	}
}

func TestOriginGateLateOlderResolutionCannotRewindAuthority(t *testing.T) {
	t.Parallel()
	older := testOriginFence("00000000-0000-4000-8000-000000000031", 1, "a")
	current := testOriginFence("00000000-0000-4000-8000-000000000032", 2, "b")
	oldEntered := make(chan struct{})
	releaseOld := make(chan struct{})
	var oldOnce sync.Once
	created := 0
	gate, err := newOriginGate(nil, 5*time.Second, "", originGateOptions{
		resolve: func(_ context.Context, _ *pgxpool.Pool, pin string) (nextcloudorigin.Fence, error) {
			if pin == older.OriginRevisionID {
				oldOnce.Do(func() { close(oldEntered) })
				<-releaseOld
				return older, nil
			}
			if pin == current.OriginRevisionID {
				return current, nil
			}
			return nextcloudorigin.Fence{}, nextcloudorigin.ErrUnavailable
		},
		makeClient: func(nextcloudorigin.Fence, time.Duration, boundClientOptions) (*Client, error) {
			created++
			return &Client{httpClient: &http.Client{}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	lateResult := make(chan error, 1)
	go func() {
		_, bindErr := gate.BindPinned(context.Background(), older.OriginRevisionID)
		lateResult <- bindErr
	}()
	<-oldEntered
	bound, err := gate.BindPinned(context.Background(), current.OriginRevisionID)
	if err != nil {
		t.Fatal(err)
	}
	close(releaseOld)
	if err := <-lateResult; !errors.Is(err, ErrOriginUnavailable) {
		t.Fatalf("late old bind error = %v", err)
	}
	gate.mu.Lock()
	gotGeneration, gotID, gotDigest := gate.globalGeneration, gate.globalID, gate.globalDigest
	gate.mu.Unlock()
	if gotGeneration != current.AuthorityGeneration || gotID != current.AuthorityGenerationID || gotDigest != current.AuthorityDigest {
		t.Fatalf("late bind rewound authority: generation=%d id=%q digest=%q", gotGeneration, gotID, gotDigest)
	}
	again, err := gate.BindPinned(context.Background(), current.OriginRevisionID)
	if err != nil || again.Client != bound.Client || created != 1 || gate.cacheLen() != 1 {
		t.Fatalf("current binding became unstable: binding=%#v created=%d cache=%d err=%v", again, created, gate.cacheLen(), err)
	}
}

func TestOriginGateRejectsSameGenerationTupleConflict(t *testing.T) {
	t.Parallel()
	current := testOriginFence("00000000-0000-4000-8000-000000000041", 2, "b")
	conflict := current
	conflict.AuthorityGenerationID = "00000000-0000-4000-8000-000000000042"
	conflict.AuthorityDigest = testDigest("c")
	created := 0
	gate, err := newOriginGate(nil, 5*time.Second, "", originGateOptions{
		resolve: func(_ context.Context, _ *pgxpool.Pool, _ string) (nextcloudorigin.Fence, error) { return current, nil },
		makeClient: func(nextcloudorigin.Fence, time.Duration, boundClientOptions) (*Client, error) {
			created++
			return &Client{httpClient: &http.Client{}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gate.BindPinned(context.Background(), current.OriginRevisionID); err != nil {
		t.Fatal(err)
	}
	if err := gate.observe(conflict); !errors.Is(err, ErrOriginUnavailable) {
		t.Fatalf("same-generation conflict error = %v", err)
	}
	gate.mu.Lock()
	gotGeneration, gotID, gotDigest := gate.globalGeneration, gate.globalID, gate.globalDigest
	gate.mu.Unlock()
	if gotGeneration != current.AuthorityGeneration || gotID != current.AuthorityGenerationID || gotDigest != current.AuthorityDigest {
		t.Fatalf("same-generation conflict adopted tuple: generation=%d id=%q digest=%q", gotGeneration, gotID, gotDigest)
	}
	if gate.cacheLen() != 0 {
		t.Fatalf("same-generation conflict retained cache=%d", gate.cacheLen())
	}
	if _, err := gate.BindPinned(context.Background(), current.OriginRevisionID); err != nil || created != 2 {
		t.Fatalf("current bind after conflict error=%v factory calls=%d", err, created)
	}
}

func TestOriginGateLRUEvictionAndClose(t *testing.T) {
	t.Parallel()
	fences := make(map[string]nextcloudorigin.Fence, originGateClientCapacity+1)
	for index := 0; index <= originGateClientCapacity; index++ {
		id := testOriginID(index + 100)
		fence := testOriginFence(id, 1, "a")
		fences[id] = fence
	}
	created := make(map[string]*Client)
	gate, err := newOriginGate(nil, 5*time.Second, "", originGateOptions{
		resolve: func(_ context.Context, _ *pgxpool.Pool, pin string) (nextcloudorigin.Fence, error) {
			return fences[pin], nil
		},
		makeClient: func(fence nextcloudorigin.Fence, _ time.Duration, _ boundClientOptions) (*Client, error) {
			client := &Client{httpClient: &http.Client{}}
			created[fence.OriginRevisionID] = client
			return client, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < originGateClientCapacity; index++ {
		if _, err := gate.BindPinned(context.Background(), testOriginID(index+100)); err != nil {
			t.Fatal(err)
		}
	}
	// Touch the oldest entry. The next insertion must evict the second-oldest,
	// proving this is an LRU rather than merely a bounded FIFO cache.
	if _, err := gate.BindPinned(context.Background(), testOriginID(100)); err != nil {
		t.Fatal(err)
	}
	if _, err := gate.BindPinned(context.Background(), testOriginID(100+originGateClientCapacity)); err != nil {
		t.Fatal(err)
	}
	if gate.cacheLen() != originGateClientCapacity {
		t.Fatalf("cache size = %d, want %d", gate.cacheLen(), originGateClientCapacity)
	}
	evictedFence := fences[testOriginID(101)]
	if gate.entries[evictedFence] != nil || gate.entries[fences[testOriginID(100)]] == nil {
		t.Fatal("least-recently-used client was not evicted")
	}
	if err := gate.Close(); err != nil || gate.cacheLen() != 0 {
		t.Fatalf("Close() error=%v cache=%d", err, gate.cacheLen())
	}
	if _, err := gate.BindPinned(context.Background(), testOriginID(101)); !errors.Is(err, ErrOriginUnavailable) {
		t.Fatalf("closed gate bind error = %v", err)
	}
}

func TestOriginGatePreflightsRequestAndPhysicalDial(t *testing.T) {
	t.Parallel()
	fence := testOriginFence("00000000-0000-4000-8000-000000000021", 1, "a")
	var mu sync.Mutex
	current := fence
	resolves := 0
	resolver := &recordingResolver{addresses: []netip.Addr{netip.MustParseAddr("8.8.8.8")}}
	dialer := &recordingDialer{}
	gate, err := newOriginGate(nil, 5*time.Second, "", originGateOptions{
		resolve: func(_ context.Context, _ *pgxpool.Pool, _ string) (nextcloudorigin.Fence, error) {
			mu.Lock()
			defer mu.Unlock()
			resolves++
			return current, nil
		},
		boundOptions: boundClientOptions{Resolver: resolver, Dialer: dialer},
	})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := gate.BindPinned(context.Background(), fence.OriginRevisionID)
	if err != nil {
		t.Fatal(err)
	}
	transport := binding.Client.httpClient.Transport.(preflightRoundTripper)
	if _, err := transport.RoundTrip(testRequest(t)); err == nil {
		t.Fatal("request unexpectedly reached a fake network")
	}
	mu.Lock()
	if resolves < 3 { // binding, logical request, then its physical dial
		mu.Unlock()
		t.Fatalf("resolves = %d, want request and dial preflights", resolves)
	}
	mu.Unlock()
	underlying := transport.next.(*http.Transport)
	if connection, err := underlying.DialContext(context.Background(), "tcp", "cloud.example.test:443"); err != nil || connection == nil {
		t.Fatalf("dial after preflight error=%v connection=%v", err, connection)
	} else {
		_ = connection.Close()
	}
	mu.Lock()
	if resolves < 4 { // plus this explicit physical dial
		mu.Unlock()
		t.Fatalf("resolves = %d, want explicit physical-dial preflight", resolves)
	}
	current = testOriginFence(fence.OriginRevisionID, 2, "b")
	mu.Unlock()
	if _, err := transport.RoundTrip(testRequest(t)); !errors.Is(err, ErrOriginUnavailable) {
		t.Fatalf("stale request error = %v", err)
	}
	if resolver.calls() != 2 { // request plus explicit dial; stale request did not reach DNS.
		t.Fatalf("DNS calls = %d, want 2", resolver.calls())
	}
	if dialer.calls() != 2 {
		t.Fatalf("dials = %d, want 2", dialer.calls())
	}
	if _, err := underlying.DialContext(context.Background(), "tcp", "cloud.example.test:443"); !errors.Is(err, ErrOriginUnavailable) {
		t.Fatalf("stale physical dial error = %v", err)
	}
}

func testOriginClientFactory(nextcloudorigin.Fence, time.Duration, boundClientOptions) (*Client, error) {
	return &Client{httpClient: &http.Client{}}, nil
}

func testOriginFence(revisionID string, generation int64, digestSuffix string) nextcloudorigin.Fence {
	return nextcloudorigin.Fence{
		OriginID:              "00000000-0000-4000-8000-0000000000a1",
		OriginRevisionID:      revisionID,
		LifecycleRevisionID:   "00000000-0000-4000-8000-0000000000b1",
		LifecycleGeneration:   1,
		AuthorityGeneration:   generation,
		AuthorityGenerationID: "00000000-0000-4000-8000-0000000000c1",
		AuthorityDigest:       testDigest(digestSuffix),
		DefinitionDigest:      testDigest("d"),
		CanonicalOrigin:       "https://cloud.example.test",
		NetworkPolicy:         nextcloudorigin.NetworkPublic,
		State:                 nextcloudorigin.LifecycleActive,
		ValidationState:       nextcloudorigin.ValidationValidated,
	}
}

func testOriginID(value int) string {
	return "00000000-0000-4000-8000-" + fmt.Sprintf("%012x", value)
}

func testDigest(suffix string) string {
	if suffix == "" {
		suffix = "0"
	}
	return strings.Repeat(suffix[:1], 64)
}

func testRequest(t *testing.T) *http.Request {
	t.Helper()
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://cloud.example.test/status.php", nil)
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func (gate *OriginGate) cacheLen() int {
	if gate == nil {
		return 0
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.lru.Len()
}
