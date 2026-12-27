package nextcloud

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNewBoundClientBuildsStrictPolicyTransport(t *testing.T) {
	t.Parallel()
	client, err := newBoundClient("HTTPS://Cloud.Example.Test:443/", networkPublic, 5*time.Second, boundClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := client.ServerURL(); got != "https://cloud.example.test" {
		t.Fatalf("ServerURL() = %q", got)
	}
	transport, ok := client.httpClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport type = %T", client.httpClient.Transport)
	}
	if transport.Proxy != nil {
		t.Fatal("bound transport must not use an HTTP proxy")
	}
	if transport.DialContext == nil {
		t.Fatal("bound transport did not install a policy dialer")
	}
	if transport.TLSClientConfig == nil || transport.TLSClientConfig.MinVersion != tls.VersionTLS12 || transport.TLSClientConfig.InsecureSkipVerify {
		t.Fatalf("TLS policy = %#v", transport.TLSClientConfig)
	}
}

func TestNewBoundClientRejectsNonProductionOriginsAndPolicies(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"http://cloud.example.test",
		"https://cloud.example.test/nextcloud",
		"https://user:password@cloud.example.test",
		"https://cloud.example.test?query=1",
		"https://cloud.example.test#fragment",
		"https://cloud.example.test.",
	} {
		if _, err := newBoundClient(raw, networkPublic, 5*time.Second, boundClientOptions{}); !errors.Is(err, errInvalidBoundOrigin) {
			t.Errorf("newBoundClient(%q) error = %v, want invalid origin", raw, err)
		}
	}
	if _, err := newBoundClient("https://cloud.example.test", networkPolicy("unknown"), 5*time.Second, boundClientOptions{}); !errors.Is(err, errInvalidNetworkPolicy) {
		t.Fatalf("invalid policy error = %v", err)
	}
}

func TestBoundDialerResolvesOnceAndDialsValidatedLiteral(t *testing.T) {
	t.Parallel()
	resolver := &recordingResolver{addresses: []netip.Addr{
		netip.MustParseAddr("2001:4860:4860::8888"),
	}}
	dialer := &recordingDialer{}
	client, err := newBoundClient("https://photos.example.test", networkPublic, 5*time.Second, boundClientOptions{
		Resolver: resolver,
		Dialer:   dialer,
	})
	if err != nil {
		t.Fatal(err)
	}
	transport := client.httpClient.Transport.(*http.Transport)
	connection, err := transport.DialContext(context.Background(), "tcp", "photos.example.test:443")
	if err != nil {
		t.Fatal(err)
	}
	if connection == nil {
		t.Fatal("DialContext returned a nil connection")
	}
	_ = connection.Close()
	if got := resolver.calls(); got != 1 {
		t.Fatalf("resolver calls = %d, want one", got)
	}
	if got := resolver.host(); got != "photos.example.test" {
		t.Fatalf("resolver host = %q", got)
	}
	if got := dialer.address(); got != "[2001:4860:4860::8888]:443" {
		t.Fatalf("dialer address = %q", got)
	}
}

func TestBoundDialerRejectsWrongEffectivePort(t *testing.T) {
	t.Parallel()
	resolver := &recordingResolver{addresses: []netip.Addr{netip.MustParseAddr("93.184.216.34")}}
	dialer := &recordingDialer{}
	client, err := newBoundClient("https://photos.example.test", networkPublic, 5*time.Second, boundClientOptions{
		Resolver: resolver,
		Dialer:   dialer,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.httpClient.Transport.(*http.Transport).DialContext(context.Background(), "tcp", "photos.example.test:8443")
	if !errors.Is(err, errOriginAddressMalformed) {
		t.Fatalf("wrong-port error = %v", err)
	}
	if resolver.calls() != 0 || dialer.calls() != 0 {
		t.Fatalf("wrong-port dial performed work: resolver=%d dialer=%d", resolver.calls(), dialer.calls())
	}

	client, err = newBoundClient("https://photos.example.test:8443", networkPublic, 5*time.Second, boundClientOptions{
		Resolver: resolver,
		Dialer:   dialer,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.httpClient.Transport.(*http.Transport).DialContext(context.Background(), "tcp", "photos.example.test:443")
	if !errors.Is(err, errOriginAddressMalformed) {
		t.Fatalf("explicit-origin wrong-port error = %v", err)
	}
}

func TestBoundDialerRejectsMixedDNSAnswerBeforeDial(t *testing.T) {
	t.Parallel()
	resolver := &recordingResolver{addresses: []netip.Addr{
		netip.MustParseAddr("93.184.216.34"),
		netip.MustParseAddr("192.168.1.20"),
	}}
	dialer := &recordingDialer{}
	client, err := newBoundClient("https://photos.example.test", networkPublic, 5*time.Second, boundClientOptions{
		Resolver: resolver,
		Dialer:   dialer,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.httpClient.Transport.(*http.Transport).DialContext(context.Background(), "tcp", "photos.example.test:443")
	if !errors.Is(err, errOriginAddressDenied) {
		t.Fatalf("mixed DNS answer error = %v", err)
	}
	if got := dialer.calls(); got != 0 {
		t.Fatalf("dialer calls = %d, want no dial", got)
	}
}

func TestBoundDialerUnmapsIPv4MappedAddress(t *testing.T) {
	t.Parallel()
	resolver := &recordingResolver{addresses: []netip.Addr{
		netip.MustParseAddr("::ffff:93.184.216.34"),
	}}
	dialer := &recordingDialer{}
	client, err := newBoundClient("https://photos.example.test", networkPublic, 5*time.Second, boundClientOptions{
		Resolver: resolver,
		Dialer:   dialer,
	})
	if err != nil {
		t.Fatal(err)
	}
	connection, err := client.httpClient.Transport.(*http.Transport).DialContext(context.Background(), "tcp", "photos.example.test:443")
	if err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()
	if got := dialer.address(); got != "93.184.216.34:443" {
		t.Fatalf("dialer address = %q, want unmapped IPv4", got)
	}
}

func TestBoundDialerTriesEachApprovedLiteralUntilSuccess(t *testing.T) {
	t.Parallel()
	resolver := &recordingResolver{addresses: []netip.Addr{
		netip.MustParseAddr("93.184.216.34"),
		netip.MustParseAddr("93.184.216.35"),
	}}
	dialer := &recordingDialer{outcomes: []error{errors.New("first address unavailable"), nil}}
	client, err := newBoundClient("https://photos.example.test", networkPublic, 5*time.Second, boundClientOptions{
		Resolver: resolver,
		Dialer:   dialer,
	})
	if err != nil {
		t.Fatal(err)
	}
	connection, err := client.httpClient.Transport.(*http.Transport).DialContext(context.Background(), "tcp", "photos.example.test:443")
	if err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()
	if got := dialer.calls(); got != 2 {
		t.Fatalf("dialer calls = %d, want two", got)
	}
	if got := dialer.addresses(); len(got) != 2 || got[0] != "93.184.216.34:443" || got[1] != "93.184.216.35:443" {
		t.Fatalf("dialer addresses = %#v", got)
	}
}

func TestBoundDialerUsesRequestedAddressFamily(t *testing.T) {
	t.Parallel()
	resolver := &recordingResolver{addresses: []netip.Addr{
		netip.MustParseAddr("2001:4860:4860::8888"),
		netip.MustParseAddr("93.184.216.34"),
	}}
	dialer := &recordingDialer{}
	client, err := newBoundClient("https://photos.example.test", networkPublic, 5*time.Second, boundClientOptions{
		Resolver: resolver,
		Dialer:   dialer,
	})
	if err != nil {
		t.Fatal(err)
	}
	connection, err := client.httpClient.Transport.(*http.Transport).DialContext(context.Background(), "tcp4", "photos.example.test:443")
	if err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()
	if got := dialer.addresses(); len(got) != 1 || got[0] != "93.184.216.34:443" {
		t.Fatalf("tcp4 dialer addresses = %#v", got)
	}
}

func TestBoundDialerReturnsClosedErrorsWithoutRemoteDetails(t *testing.T) {
	t.Parallel()
	resolverError := errors.New("resolver leaked 192.168.1.20 and operator secret")
	resolver := &recordingResolver{err: resolverError}
	dialer := &recordingDialer{}
	client, err := newBoundClient("https://photos.example.test", networkPublic, 5*time.Second, boundClientOptions{
		Resolver: resolver,
		Dialer:   dialer,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.httpClient.Transport.(*http.Transport).DialContext(context.Background(), "tcp", "photos.example.test:443")
	if !errors.Is(err, errOriginResolutionFailed) || strings.Contains(err.Error(), "192.168.1.20") || strings.Contains(err.Error(), "operator secret") {
		t.Fatalf("resolver error = %v", err)
	}

	resolver = &recordingResolver{addresses: []netip.Addr{netip.MustParseAddr("93.184.216.34")}}
	dialer = &recordingDialer{outcomes: []error{errors.New("dial leaked 93.184.216.34 and operator secret")}}
	client, err = newBoundClient("https://photos.example.test", networkPublic, 5*time.Second, boundClientOptions{
		Resolver: resolver,
		Dialer:   dialer,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.httpClient.Transport.(*http.Transport).DialContext(context.Background(), "tcp", "photos.example.test:443")
	if !errors.Is(err, errOriginDialFailed) || strings.Contains(err.Error(), "93.184.216.34") || strings.Contains(err.Error(), "operator secret") {
		t.Fatalf("dial error = %v", err)
	}
}

func TestBoundDialerRejectsZonesAndLiteralPolicyViolations(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		policy networkPolicy
		addr   netip.Addr
		want   error
	}{
		{name: "zoned", policy: networkPrivateLAN, addr: netip.MustParseAddr("fe80::1%eth0"), want: errOriginAddressDenied},
		{name: "public private", policy: networkPublic, addr: netip.MustParseAddr("10.0.0.8"), want: errOriginAddressDenied},
		{name: "public cgnat", policy: networkPublic, addr: netip.MustParseAddr("100.64.0.8"), want: errOriginAddressDenied},
		{name: "public documentation", policy: networkPublic, addr: netip.MustParseAddr("2001:db8::8"), want: errOriginAddressDenied},
		{name: "private loopback", policy: networkPrivateLAN, addr: netip.MustParseAddr("127.0.0.1"), want: errOriginAddressDenied},
		{name: "private link local", policy: networkPrivateLAN, addr: netip.MustParseAddr("fe80::8"), want: errOriginAddressDenied},
		{name: "private multicast", policy: networkPrivateLAN, addr: netip.MustParseAddr("ff02::1"), want: errOriginAddressDenied},
		{name: "private rfc1918", policy: networkPrivateLAN, addr: netip.MustParseAddr("192.168.1.8"), want: nil},
		{name: "private ula", policy: networkPrivateLAN, addr: netip.MustParseAddr("fd12:3456::8"), want: nil},
		{name: "public global", policy: networkPublic, addr: netip.MustParseAddr("93.184.216.34"), want: nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolver := &recordingResolver{addresses: []netip.Addr{test.addr}}
			dialer := &recordingDialer{}
			client, err := newBoundClient("https://photos.example.test", test.policy, 5*time.Second, boundClientOptions{
				Resolver: resolver,
				Dialer:   dialer,
			})
			if err != nil {
				t.Fatal(err)
			}
			connection, err := client.httpClient.Transport.(*http.Transport).DialContext(context.Background(), "tcp", "photos.example.test:443")
			if test.want != nil {
				if !errors.Is(err, test.want) {
					t.Fatalf("DialContext() error = %v, want %v", err, test.want)
				}
				if dialer.calls() != 0 {
					t.Fatal("disallowed address was dialed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			_ = connection.Close()
			if dialer.calls() != 1 {
				t.Fatalf("dialer calls = %d, want one", dialer.calls())
			}
		})
	}
}

func TestBoundDialerHonorsCanceledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resolver := &recordingResolver{addresses: []netip.Addr{netip.MustParseAddr("93.184.216.34")}}
	dialer := &recordingDialer{}
	client, err := newBoundClient("https://photos.example.test", networkPublic, 5*time.Second, boundClientOptions{
		Resolver: resolver,
		Dialer:   dialer,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.httpClient.Transport.(*http.Transport).DialContext(ctx, "tcp", "photos.example.test:443")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("DialContext() error = %v, want context.Canceled", err)
	}
	if resolver.calls() != 0 || dialer.calls() != 0 {
		t.Fatalf("canceled dial performed work: resolver=%d dialer=%d", resolver.calls(), dialer.calls())
	}
}

func TestBoundClientRedirectsStayOnHTTPSAuthority(t *testing.T) {
	t.Parallel()
	client, err := newBoundClient("https://Cloud.Example.Test:443", networkPublic, 5*time.Second, boundClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	check := client.httpClient.CheckRedirect
	base := client.baseURL
	for _, test := range []struct {
		name    string
		url     string
		wantErr bool
	}{
		{name: "same authority", url: "https://cloud.example.test/ocs/v2.php", wantErr: false},
		{name: "explicit default port", url: "https://cloud.example.test:443/ocs/v2.php", wantErr: false},
		{name: "different port", url: "https://cloud.example.test:8443/ocs/v2.php", wantErr: true},
		{name: "different host", url: "https://other.example.test/ocs/v2.php", wantErr: true},
		{name: "downgrade", url: "http://cloud.example.test/ocs/v2.php", wantErr: true},
		{name: "userinfo", url: "https://user@cloud.example.test/ocs/v2.php", wantErr: true},
		{name: "fragment", url: "https://cloud.example.test/ocs/v2.php#fragment", wantErr: true},
		{name: "force query", url: "https://cloud.example.test/ocs/v2.php?", wantErr: true},
		{name: "opaque", url: "https:cloud.example.test/ocs/v2.php", wantErr: true},
		{name: "missing host", url: "https:/ocs/v2.php", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, err := http.NewRequest(http.MethodGet, test.url, http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			err = check(request, []*http.Request{dummyRedirectRequest(base)})
			if (err != nil) != test.wantErr {
				t.Fatalf("CheckRedirect() error = %v, want error=%t", err, test.wantErr)
			}
		})
	}
	request, err := http.NewRequest(http.MethodGet, base.String(), http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if err := check(request, make([]*http.Request, boundClientMaxRedirects)); err == nil {
		t.Fatal("redirect hop bound was not enforced")
	}
}

func TestBoundClientMutationClientsRetainNoFollowBehavior(t *testing.T) {
	t.Parallel()
	client, err := newBoundClient("https://cloud.example.test", networkPublic, 5*time.Second, boundClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodGet, client.baseURL.String(), http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.davMutationHTTPClient().CheckRedirect(request, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("mutation redirect error = %v", err)
	}
	if err := client.davUploadHTTPClient().CheckRedirect(request, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("upload redirect error = %v", err)
	}
}

type recordingResolver struct {
	mu        sync.Mutex
	count     int
	lastHost  string
	addresses []netip.Addr
	err       error
}

func (resolver *recordingResolver) LookupNetIP(ctx context.Context, _ string, host string) ([]netip.Addr, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	resolver.count++
	resolver.lastHost = host
	if resolver.err != nil {
		return nil, resolver.err
	}
	return append([]netip.Addr(nil), resolver.addresses...), nil
}

func (resolver *recordingResolver) calls() int {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	return resolver.count
}

func (resolver *recordingResolver) host() string {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	return resolver.lastHost
}

type recordingDialer struct {
	mu       sync.Mutex
	count    int
	address_ string
	seen     []string
	outcomes []error
}

func (dialer *recordingDialer) DialContext(ctx context.Context, _ string, address string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dialer.mu.Lock()
	call := dialer.count
	dialer.count++
	dialer.address_ = address
	dialer.seen = append(dialer.seen, address)
	var outcome error
	if call < len(dialer.outcomes) {
		outcome = dialer.outcomes[call]
	}
	dialer.mu.Unlock()
	if outcome != nil {
		return nil, outcome
	}
	left, right := net.Pipe()
	_ = right.Close()
	return left, nil
}

func (dialer *recordingDialer) calls() int {
	dialer.mu.Lock()
	defer dialer.mu.Unlock()
	return dialer.count
}

func (dialer *recordingDialer) address() string {
	dialer.mu.Lock()
	defer dialer.mu.Unlock()
	return dialer.address_
}

func (dialer *recordingDialer) addresses() []string {
	dialer.mu.Lock()
	defer dialer.mu.Unlock()
	return append([]string(nil), dialer.seen...)
}

func dummyRedirectRequest(base *url.URL) *http.Request {
	request, _ := http.NewRequest(http.MethodGet, base.String(), strings.NewReader(""))
	return request
}
