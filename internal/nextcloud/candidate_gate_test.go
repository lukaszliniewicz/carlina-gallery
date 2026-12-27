package nextcloud

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

func TestCandidateGateBindsOnlyTheExactStagedCandidate(t *testing.T) {
	t.Parallel()
	candidate := candidateGateFenceForTest()
	current := candidate
	resolveCalls := 0
	makeCalls := 0
	gate, err := newCandidateGate(nil, 5*time.Second, candidateGateOptions{
		resolve: func(_ context.Context, _ *pgxpool.Pool, revisionID string) (nextcloudorigin.CandidateFence, error) {
			resolveCalls++
			if revisionID != candidate.OriginRevisionID {
				return nextcloudorigin.CandidateFence{}, nextcloudorigin.ErrUnavailable
			}
			return current, nil
		},
		makeClient: func(got nextcloudorigin.CandidateFence, timeout time.Duration, options boundClientOptions) (*Client, error) {
			makeCalls++
			if got != candidate || timeout != 5*time.Second || options.Preflight == nil {
				return nil, errors.New("candidate factory received the wrong binding")
			}
			return &Client{httpClient: &http.Client{}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := gate.Bind(context.Background(), candidate)
	if err != nil {
		t.Fatal(err)
	}
	if binding == nil || binding.client == nil || binding.Fence != candidate {
		t.Fatalf("binding = %#v, want exact candidate", binding)
	}
	if resolveCalls != 1 || makeCalls != 1 {
		t.Fatalf("resolve calls=%d factory calls=%d, want 1/1", resolveCalls, makeCalls)
	}
	if err := binding.Close(); err != nil {
		t.Fatal(err)
	}
	if err := binding.Close(); err != nil {
		t.Fatal(err)
	}

	stale := candidate
	stale.LifecycleGeneration++
	current = stale
	if _, err := gate.Bind(context.Background(), candidate); !errors.Is(err, ErrCandidateUnavailable) {
		t.Fatalf("stale candidate bind error=%v, want closed unavailable", err)
	}
	if makeCalls != 1 {
		t.Fatalf("factory calls after stale candidate=%d, want 1", makeCalls)
	}
}

func TestCandidateGatePreflightsEachRequestAndPhysicalDialAgainstFullFence(t *testing.T) {
	t.Parallel()
	candidate := candidateGateFenceForTest()
	var mu sync.Mutex
	current := candidate
	candidateResolves := 0
	resolver := &recordingResolver{addresses: []netip.Addr{netip.MustParseAddr("192.168.1.10")}}
	dialer := &recordingDialer{}
	gate, err := newCandidateGate(nil, 5*time.Second, candidateGateOptions{
		resolve: func(_ context.Context, _ *pgxpool.Pool, _ string) (nextcloudorigin.CandidateFence, error) {
			mu.Lock()
			defer mu.Unlock()
			candidateResolves++
			return current, nil
		},
		boundOptions: boundClientOptions{Resolver: resolver, Dialer: dialer},
	})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := gate.Bind(context.Background(), candidate)
	if err != nil {
		t.Fatal(err)
	}
	defer binding.Close()
	preflightTransport, ok := binding.client.httpClient.Transport.(preflightRoundTripper)
	if !ok {
		t.Fatalf("transport type=%T, want preflightRoundTripper", binding.client.httpClient.Transport)
	}
	underlying, ok := preflightTransport.next.(*http.Transport)
	if !ok {
		t.Fatalf("underlying transport type=%T, want *http.Transport", preflightTransport.next)
	}
	if _, err := preflightTransport.RoundTrip(testRequest(t)); err == nil {
		t.Fatal("request unexpectedly reached a fake network")
	}
	if _, err := underlying.DialContext(context.Background(), "tcp", "cloud.example.test:443"); err != nil {
		t.Fatalf("current physical dial error=%v", err)
	}
	mu.Lock()
	resolved := candidateResolves
	mu.Unlock()
	if resolved < 4 {
		t.Fatalf("candidate resolves=%d, want bind, request, and dial preflights", resolved)
	}
	if got := dialer.calls(); got != 2 {
		t.Fatalf("current physical dials=%d, want request and explicit dial", got)
	}

	changed := candidate
	changed.AuthorityGeneration++
	mu.Lock()
	current = changed
	mu.Unlock()
	mu.Lock()
	resolvesBefore := candidateResolves
	mu.Unlock()
	dialsBefore := dialer.calls()
	if _, err := preflightTransport.RoundTrip(testRequest(t)); !errors.Is(err, ErrCandidateUnavailable) {
		t.Fatalf("stale logical request error=%v, want closed unavailable", err)
	}
	mu.Lock()
	resolvesAfterRequest := candidateResolves
	mu.Unlock()
	if resolvesAfterRequest != resolvesBefore+1 || dialer.calls() != dialsBefore {
		t.Fatalf("stale logical request reached transport: resolves=%d dials=%d", resolvesAfterRequest, dialer.calls())
	}
	if _, err := underlying.DialContext(context.Background(), "tcp", "cloud.example.test:443"); !errors.Is(err, ErrCandidateUnavailable) {
		t.Fatalf("stale physical dial error=%v, want closed unavailable", err)
	}
	mu.Lock()
	resolvesAfterDial := candidateResolves
	mu.Unlock()
	if resolvesAfterDial != resolvesAfterRequest+1 {
		t.Fatalf("stale physical dial candidate resolves=%d, want %d", resolvesAfterDial, resolvesAfterRequest+1)
	}
	if dialer.calls() != dialsBefore {
		t.Fatalf("stale physical dial reached dialer: calls=%d", dialer.calls())
	}
}

func TestCandidateBindingReusesBoundNetworkAndRedirectPolicy(t *testing.T) {
	t.Parallel()
	candidate := candidateGateFenceForTest()
	resolver := &recordingResolver{addresses: []netip.Addr{netip.MustParseAddr("192.168.1.10")}}
	gate, err := newCandidateGate(nil, 5*time.Second, candidateGateOptions{
		resolve: func(context.Context, *pgxpool.Pool, string) (nextcloudorigin.CandidateFence, error) {
			return candidate, nil
		},
		boundOptions: boundClientOptions{Resolver: resolver, Dialer: &recordingDialer{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := gate.Bind(context.Background(), candidate)
	if err != nil {
		t.Fatal(err)
	}
	defer binding.Close()
	if got := binding.ServerURL(); got != candidate.CanonicalOrigin {
		t.Fatalf("ServerURL=%q, want %q", got, candidate.CanonicalOrigin)
	}
	transport, ok := binding.client.httpClient.Transport.(preflightRoundTripper)
	if !ok {
		t.Fatalf("transport type=%T, want preflightRoundTripper", binding.client.httpClient.Transport)
	}
	underlying, ok := transport.next.(*http.Transport)
	if !ok {
		t.Fatalf("underlying transport type=%T, want *http.Transport", transport.next)
	}
	if underlying.Proxy != nil || underlying.TLSClientConfig == nil || underlying.TLSClientConfig.MinVersion != tls.VersionTLS12 || underlying.TLSClientConfig.InsecureSkipVerify {
		t.Fatalf("candidate transport policy = proxy_set=%t tls=%#v", underlying.Proxy != nil, underlying.TLSClientConfig)
	}
	check := binding.client.httpClient.CheckRedirect
	base := binding.client.baseURL
	for _, test := range []struct {
		name string
		url  string
		want bool
	}{
		{name: "same authority", url: "https://cloud.example.test/ocs/v2.php", want: false},
		{name: "different host", url: "https://other.example.test/ocs/v2.php", want: true},
		{name: "downgrade", url: "http://cloud.example.test/ocs/v2.php", want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, err := http.NewRequest(http.MethodGet, test.url, http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			err = check(request, []*http.Request{dummyRedirectRequest(base)})
			if (err != nil) != test.want {
				t.Fatalf("CheckRedirect error=%v, want error=%t", err, test.want)
			}
		})
	}
	if _, err := underlying.DialContext(context.Background(), "tcp", "cloud.example.test:443"); err != nil {
		t.Fatalf("private policy should allow private address: %v", err)
	}
}

func TestCandidateGateRejectsNonCandidateStatesAndNeverFallsBackToActiveGate(t *testing.T) {
	t.Parallel()
	base := candidateGateFenceForTest()
	for _, test := range []struct {
		name string
		edit func(*nextcloudorigin.CandidateFence)
	}{
		{name: "validated", edit: func(candidate *nextcloudorigin.CandidateFence) {
			candidate.ValidationState = nextcloudorigin.ValidationValidated
			candidate.ValidationID = 0
		}},
		{name: "active", edit: func(candidate *nextcloudorigin.CandidateFence) {
			candidate.State = nextcloudorigin.LifecycleActive
		}},
		{name: "paused", edit: func(candidate *nextcloudorigin.CandidateFence) {
			candidate.State = nextcloudorigin.LifecyclePaused
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := base
			test.edit(&candidate)
			factoryCalled := false
			gate, err := newCandidateGate(nil, 5*time.Second, candidateGateOptions{
				resolve: func(context.Context, *pgxpool.Pool, string) (nextcloudorigin.CandidateFence, error) {
					return candidate, nil
				},
				makeClient: func(nextcloudorigin.CandidateFence, time.Duration, boundClientOptions) (*Client, error) {
					factoryCalled = true
					return &Client{httpClient: &http.Client{}}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := gate.Bind(context.Background(), candidate); !errors.Is(err, ErrCandidateUnavailable) {
				t.Fatalf("non-candidate bind error=%v, want closed unavailable", err)
			}
			if factoryCalled {
				t.Fatal("non-candidate state reached client factory")
			}
		})
	}

	gate, err := newCandidateGate(nil, 5*time.Second, candidateGateOptions{
		resolve: func(context.Context, *pgxpool.Pool, string) (nextcloudorigin.CandidateFence, error) {
			return nextcloudorigin.CandidateFence{}, nextcloudorigin.ErrUnavailable
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gate.Bind(context.Background(), base); !errors.Is(err, ErrCandidateUnavailable) {
		t.Fatalf("resolver failure error=%v, want closed unavailable", err)
	}
}

func candidateGateFenceForTest() nextcloudorigin.CandidateFence {
	definitionDigest, err := nextcloudorigin.DefinitionDigest("https://cloud.example.test", nextcloudorigin.NetworkPrivateLAN)
	if err != nil {
		panic(err)
	}
	return nextcloudorigin.CandidateFence{
		Fence: nextcloudorigin.Fence{
			OriginID:              "00000000-0000-4000-8000-0000000000a1",
			OriginRevisionID:      "00000000-0000-4000-8000-0000000000a2",
			LifecycleRevisionID:   "00000000-0000-4000-8000-0000000000a3",
			LifecycleGeneration:   1,
			AuthorityGeneration:   1,
			AuthorityGenerationID: "00000000-0000-4000-8000-0000000000a4",
			AuthorityDigest:       strings.Repeat("a", 64),
			DefinitionDigest:      definitionDigest,
			CanonicalOrigin:       "https://cloud.example.test",
			NetworkPolicy:         nextcloudorigin.NetworkPrivateLAN,
			State:                 nextcloudorigin.LifecycleStaged,
			ValidationState:       nextcloudorigin.ValidationUnvalidated,
		},
	}
}
