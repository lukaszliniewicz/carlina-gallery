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

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/safedial"
)

func TestNewBoundClientBuildsStrictPolicyTransport(t *testing.T) {
	t.Parallel()
	client, err := newBoundClient(nextcloudsettings.Server{URL: "HTTPS://Cloud.Example.Test:443/"}, 5*time.Second, boundClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := client.baseURL.String(); got != "https://cloud.example.test" {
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

func TestNewBoundClientRejectsAnythingButAnHTTPSServer(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"http://cloud.example.test",
		"https://cloud.example.test/nextcloud",
		"https://user:password@cloud.example.test",
		"https://cloud.example.test?query=1",
		"https://cloud.example.test#fragment",
		"https://cloud.example.test.",
	} {
		if _, err := newBoundClient(nextcloudsettings.Server{URL: raw}, 5*time.Second, boundClientOptions{}); !errors.Is(err, nextcloudsettings.ErrInvalidAddress) {
			t.Errorf("newBoundClient(%q) error = %v, want an invalid address", raw, err)
		}
	}
}

func TestBoundDialerResolvesOnceAndDialsValidatedLiteral(t *testing.T) {
	t.Parallel()
	resolver := &recordingResolver{addresses: []netip.Addr{
		netip.MustParseAddr("2001:4860:4860::8888"),
	}}
	dialer := &recordingDialer{}
	client, err := newBoundClient(nextcloudsettings.Server{URL: "https://photos.example.test"}, 5*time.Second, boundClientOptions{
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
	client, err := newBoundClient(nextcloudsettings.Server{URL: "https://photos.example.test"}, 5*time.Second, boundClientOptions{
		Resolver: resolver,
		Dialer:   dialer,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.httpClient.Transport.(*http.Transport).DialContext(context.Background(), "tcp", "photos.example.test:8443")
	if !errors.Is(err, safedial.ErrMalformed) {
		t.Fatalf("wrong-port error = %v", err)
	}
	if resolver.calls() != 0 || dialer.calls() != 0 {
		t.Fatalf("wrong-port dial performed work: resolver=%d dialer=%d", resolver.calls(), dialer.calls())
	}

	client, err = newBoundClient(nextcloudsettings.Server{URL: "https://photos.example.test:8443"}, 5*time.Second, boundClientOptions{
		Resolver: resolver,
		Dialer:   dialer,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.httpClient.Transport.(*http.Transport).DialContext(context.Background(), "tcp", "photos.example.test:443")
	if !errors.Is(err, safedial.ErrMalformed) {
		t.Fatalf("wrong port of an address with a port: error = %v", err)
	}
}

func TestBoundDialerRejectsMixedDNSAnswerBeforeDial(t *testing.T) {
	t.Parallel()
	resolver := &recordingResolver{addresses: []netip.Addr{
		netip.MustParseAddr("93.184.216.34"),
		netip.MustParseAddr("192.168.1.20"),
	}}
	dialer := &recordingDialer{}
	client, err := newBoundClient(nextcloudsettings.Server{URL: "https://photos.example.test"}, 5*time.Second, boundClientOptions{
		Resolver: resolver,
		Dialer:   dialer,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.httpClient.Transport.(*http.Transport).DialContext(context.Background(), "tcp", "photos.example.test:443")
	if !errors.Is(err, safedial.ErrRefused) {
		t.Fatalf("mixed DNS answer error = %v", err)
	}
	if got := dialer.calls(); got != 0 {
		t.Fatalf("dialer calls = %d, want no dial", got)
	}
}

func TestBoundDialerRejectsZonesAndLiteralPolicyViolations(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		ownNetwork bool
		addr       netip.Addr
		want       error
	}{
		{name: "zoned", ownNetwork: true, addr: netip.MustParseAddr("fe80::1%eth0"), want: safedial.ErrRefused},
		{name: "public private", addr: netip.MustParseAddr("10.0.0.8"), want: safedial.ErrRefused},
		{name: "public cgnat", addr: netip.MustParseAddr("100.64.0.8"), want: safedial.ErrRefused},
		{name: "public documentation", addr: netip.MustParseAddr("2001:db8::8"), want: safedial.ErrRefused},
		{name: "private loopback", ownNetwork: true, addr: netip.MustParseAddr("127.0.0.1"), want: safedial.ErrRefused},
		{name: "private link local", ownNetwork: true, addr: netip.MustParseAddr("fe80::8"), want: safedial.ErrRefused},
		{name: "private multicast", ownNetwork: true, addr: netip.MustParseAddr("ff02::1"), want: safedial.ErrRefused},
		{name: "private vpn", ownNetwork: true, addr: netip.MustParseAddr("100.64.0.8"), want: nil},
		{name: "private rfc1918", ownNetwork: true, addr: netip.MustParseAddr("192.168.1.8"), want: nil},
		{name: "private ula", ownNetwork: true, addr: netip.MustParseAddr("fd12:3456::8"), want: nil},
		{name: "public global", addr: netip.MustParseAddr("93.184.216.34"), want: nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolver := &recordingResolver{addresses: []netip.Addr{test.addr}}
			dialer := &recordingDialer{}
			client, err := newBoundClient(nextcloudsettings.Server{URL: "https://photos.example.test", OwnNetwork: test.ownNetwork}, 5*time.Second, boundClientOptions{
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

func TestBoundClientRedirectsStayOnHTTPSAuthority(t *testing.T) {
	t.Parallel()
	client, err := newBoundClient(nextcloudsettings.Server{URL: "https://Cloud.Example.Test:443"}, 5*time.Second, boundClientOptions{})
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
	client, err := newBoundClient(nextcloudsettings.Server{URL: "https://cloud.example.test"}, 5*time.Second, boundClientOptions{})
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
}

func (resolver *recordingResolver) LookupNetIP(ctx context.Context, _ string, host string) ([]netip.Addr, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	resolver.count++
	resolver.lastHost = host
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
}

func (dialer *recordingDialer) DialContext(ctx context.Context, _ string, address string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dialer.mu.Lock()
	dialer.count++
	dialer.address_ = address
	dialer.mu.Unlock()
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

func dummyRedirectRequest(base *url.URL) *http.Request {
	request, _ := http.NewRequest(http.MethodGet, base.String(), strings.NewReader(""))
	return request
}
