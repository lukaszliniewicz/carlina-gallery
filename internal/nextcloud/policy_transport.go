package nextcloud

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

const (
	// boundClientMaxRedirects is deliberately small: a Nextcloud origin may
	// select a different path, but it may not turn the connector into a
	// general-purpose redirect client.
	boundClientMaxRedirects = 4

	minimumBoundTLSVersion = tls.VersionTLS12
)

var (
	errInvalidBoundOrigin     = errors.New("invalid Nextcloud HTTPS origin")
	errInvalidNetworkPolicy   = errors.New("invalid Nextcloud network policy")
	errOriginAddressDenied    = errors.New("nextcloud origin address denied by network policy")
	errOriginAddressMalformed = errors.New("malformed Nextcloud origin address")
	errOriginResolutionFailed = errors.New("nextcloud origin address resolution failed")
	errOriginDialFailed       = errors.New("nextcloud origin dial failed")
)

// networkPolicy is the transport policy used by a bound client.  The alias
// keeps network policy's canonical values in the authority package while
// allowing the future OriginGate to use the authority value without exposing
// transport construction before that boundary exists.
type networkPolicy = nextcloudorigin.NetworkPolicy

const (
	networkPublic     = nextcloudorigin.NetworkPublic
	networkPrivateLAN = nextcloudorigin.NetworkPrivateLAN
)

// dnsResolver is the small resolver seam required by the bound transport.
// net.Resolver implements it directly.  Implementations must return the
// complete answer set: one disallowed address rejects the whole answer.
type dnsResolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

// literalDialer is the dial seam used after DNS policy validation.  The
// address passed to DialContext is always a literal produced by netip and
// net.JoinHostPort, never the original hostname.
type literalDialer interface {
	DialContext(context.Context, string, string) (net.Conn, error)
}

// boundClientOptions supplies deterministic seams for policy transport tests.
// A nil resolver or dialer selects the system resolver or a net.Dialer.
type boundClientOptions struct {
	Resolver  dnsResolver
	Dialer    literalDialer
	Preflight func(context.Context) error
}

// newBoundClient constructs a client for one strict, credential-free HTTPS
// origin. It is intentionally separate from newLegacyClient: package-local
// protocol tests can still use HTTP servers and path-mounted fixtures, while
// runtime callers have no exported raw-client constructor.
//
// Remote I/O is still performed by the existing Client methods.  This
// constructor only supplies the policy-enforced HTTP transport and does not
// perform a DNS lookup or make a network request itself.
func newBoundClient(rawOrigin string, policy networkPolicy, timeout time.Duration, options boundClientOptions) (*Client, error) {
	canonicalOrigin, err := nextcloudorigin.NormalizeCanonicalOrigin(rawOrigin)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidBoundOrigin, err)
	}
	if policy != networkPublic && policy != networkPrivateLAN {
		return nil, fmt.Errorf("%w: %q", errInvalidNetworkPolicy, policy)
	}
	if timeout < time.Second || timeout > 2*time.Minute {
		return nil, fmt.Errorf("nextcloud request timeout must be between one second and two minutes")
	}
	baseURL, err := url.Parse(canonicalOrigin)
	if err != nil {
		// NormalizeCanonicalOrigin already parsed and validated this value; keep
		// the invariant explicit if that implementation ever changes.
		return nil, fmt.Errorf("%w: canonical origin: %v", errInvalidBoundOrigin, err)
	}

	resolver := options.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dialer := options.Dialer
	if dialer == nil {
		dialer = &net.Dialer{Timeout: minDuration(timeout, 10*time.Second), KeepAlive: 30 * time.Second}
	}
	transport := newBoundTransport(baseURL, policy, resolver, dialer, timeout, options.Preflight)
	var roundTripper http.RoundTripper = transport
	if options.Preflight != nil {
		roundTripper = preflightRoundTripper{next: transport, preflight: options.Preflight}
	}
	client := &Client{baseURL: baseURL, userAgent: defaultUserAgent}
	client.httpClient = &http.Client{
		Timeout:   timeout,
		Transport: roundTripper,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) >= boundClientMaxRedirects {
				return fmt.Errorf("too many nextcloud redirects")
			}
			if !sameBoundAuthority(baseURL, request.URL) {
				return fmt.Errorf("nextcloud redirect left the configured HTTPS origin")
			}
			return nil
		},
	}
	return client, nil
}

func newBoundTransport(baseURL *url.URL, policy networkPolicy, resolver dnsResolver, dialer literalDialer, timeout time.Duration, preflight func(context.Context) error) *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           boundDialContext(baseURL, policy, resolver, dialer, preflight),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   minDuration(timeout, 10*time.Second),
		ResponseHeaderTimeout: minDuration(timeout, 30*time.Second),
		TLSClientConfig: &tls.Config{
			MinVersion:         minimumBoundTLSVersion,
			InsecureSkipVerify: false,
		},
	}
}

// preflightRoundTripper makes the fence check part of every logical HTTP
// request. The dialer below repeats it for every physical connection, because
// a pooled transport is free to dial after a request has started.
type preflightRoundTripper struct {
	next      http.RoundTripper
	preflight func(context.Context) error
}

func (roundTripper preflightRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if request == nil || request.Context() == nil {
		return nil, errors.New("nextcloud origin request requires a context")
	}
	if err := roundTripper.preflight(request.Context()); err != nil {
		return nil, err
	}
	return roundTripper.next.RoundTrip(request)
}

func boundDialContext(baseURL *url.URL, policy networkPolicy, resolver dnsResolver, dialer literalDialer, preflight func(context.Context) error) func(context.Context, string, string) (net.Conn, error) {
	hostname := baseURL.Hostname()
	effectivePort := baseURL.Port()
	if effectivePort == "" {
		effectivePort = "443"
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if ctx == nil {
			return nil, errors.New("nextcloud origin dial requires a context")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if preflight != nil {
			if err := preflight(ctx); err != nil {
				return nil, err
			}
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil || host == "" || !validTCPPort(port) || port != effectivePort {
			return nil, errOriginAddressMalformed
		}
		// The transport should provide the configured origin authority.  Keep
		// this check local to the seam as well so a future caller cannot use the
		// policy dialer to smuggle an unrelated host into the connection pool.
		if !strings.EqualFold(host, hostname) {
			if parsed, parseErr := netip.ParseAddr(host); parseErr != nil || parsed.String() != hostname {
				return nil, errOriginAddressMalformed
			}
		}

		candidate, literal := parseLiteralAddress(host)
		if literal {
			if !originAddressAllowed(candidate, policy) {
				return nil, errOriginAddressDenied
			}
			if !addressMatchesNetwork(candidate, network) {
				return nil, errOriginAddressMalformed
			}
			return dialLiteral(ctx, dialer, network, candidate, port)
		}
		if strings.Contains(host, "%") {
			return nil, errOriginAddressDenied
		}
		addresses, err := resolver.LookupNetIP(ctx, resolverNetwork(network), host)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if errors.Is(err, context.Canceled) {
				return nil, context.Canceled
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, context.DeadlineExceeded
			}
			return nil, errOriginResolutionFailed
		}
		if len(addresses) == 0 {
			return nil, errOriginResolutionFailed
		}
		// Validate the complete answer before dialing any member.  This is
		// intentionally not a first-allowed-address policy: mixed DNS answers
		// must fail closed rather than turning DNS order into a security choice.
		validated := make([]netip.Addr, 0, len(addresses))
		for _, address := range addresses {
			address = address.Unmap()
			if !originAddressAllowed(address, policy) {
				return nil, errOriginAddressDenied
			}
			if addressMatchesNetwork(address, network) {
				validated = append(validated, address)
			}
		}
		if len(validated) == 0 {
			return nil, errOriginResolutionFailed
		}
		for _, address := range validated {
			connection, dialErr := dialLiteral(ctx, dialer, network, address, port)
			if dialErr == nil {
				return connection, nil
			}
			if errors.Is(dialErr, context.Canceled) || errors.Is(dialErr, context.DeadlineExceeded) {
				return nil, dialErr
			}
		}
		return nil, errOriginDialFailed
	}
}

func addressMatchesNetwork(address netip.Addr, network string) bool {
	switch network {
	case "tcp4":
		return address.Is4()
	case "tcp6":
		return address.Is6()
	default:
		return true
	}
}

func resolverNetwork(network string) string {
	switch network {
	case "tcp4":
		return "ip4"
	case "tcp6":
		return "ip6"
	default:
		return "ip"
	}
}

func parseLiteralAddress(host string) (netip.Addr, bool) {
	address, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return address.Unmap(), true
}

func dialLiteral(ctx context.Context, dialer literalDialer, network string, address netip.Addr, port string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	connection, err := dialer.DialContext(ctx, network, net.JoinHostPort(address.String(), port))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if errors.Is(err, context.Canceled) {
			return nil, context.Canceled
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, errOriginDialFailed
	}
	if connection == nil {
		return nil, errOriginDialFailed
	}
	return connection, nil
}

func validTCPPort(raw string) bool {
	port, err := strconv.ParseUint(raw, 10, 16)
	return err == nil && port > 0
}

func sameBoundAuthority(baseURL, candidate *url.URL) bool {
	if baseURL == nil || candidate == nil || candidate.Host == "" || candidate.User != nil ||
		candidate.Opaque != "" || candidate.Fragment != "" || candidate.ForceQuery ||
		!strings.EqualFold(candidate.Scheme, "https") {
		return false
	}
	canonical, err := nextcloudorigin.NormalizeCanonicalOrigin("https://" + candidate.Host)
	return err == nil && canonical == baseURL.String()
}

func originAddressAllowed(address netip.Addr, policy networkPolicy) bool {
	address = address.Unmap()
	if !address.IsValid() || address.Zone() != "" {
		return false
	}
	if policy == networkPrivateLAN {
		return isRFC1918OrULA(address)
	}
	if policy != networkPublic || !address.IsGlobalUnicast() {
		return false
	}
	// IsGlobalUnicast intentionally includes IPv6 space outside the IANA
	// global-unicast block.  Public origins may use only the globally
	// routable 2000::/3 space after the explicit special-range exclusions.
	if address.Is6() && !globalIPv6Prefix.Contains(address) {
		return false
	}
	return !isSpecialOrReserved(address)
}

func isRFC1918OrULA(address netip.Addr) bool {
	for _, prefix := range privateOriginPrefixes {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

func isSpecialOrReserved(address netip.Addr) bool {
	for _, prefix := range specialOriginPrefixes {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

var privateOriginPrefixes = [...]netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("fc00::/7"),
}

var globalIPv6Prefix = netip.MustParsePrefix("2000::/3")

// netip.Addr.IsGlobalUnicast intentionally includes private-use addresses, so
// public policy needs this explicit deny list in addition to the standard
// loopback/link-local/multicast/unspecified checks.
var specialOriginPrefixes = [...]netip.Prefix{
	// IPv4 special, private, documentation, benchmarking, CGNAT, and
	// reserved ranges (the broad ranges also cover multicast/loopback/etc.).
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.31.196.0/24"),
	netip.MustParsePrefix("192.52.193.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("192.175.48.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	// IPv6 special, ULA, documentation, benchmarking, and transition/
	// reserved ranges.  Loopback, link-local, multicast and unspecified are
	// also covered explicitly by IsGlobalUnicast, but remain listed here to
	// document the deny policy independently of netip's classification table.
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:1::/32"),
	netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("2001:3::/32"),
	netip.MustParsePrefix("2001:4:112::/48"),
	netip.MustParsePrefix("2001:10::/28"),
	netip.MustParsePrefix("2001:20::/28"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("ff00::/8"),
}

func minDuration(first, second time.Duration) time.Duration {
	if first < second {
		return first
	}
	return second
}
