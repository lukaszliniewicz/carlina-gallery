package nextcloud

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/safedial"
)

const (
	// boundClientMaxRedirects is deliberately small: a Nextcloud origin may
	// select a different path, but it may not turn the connector into a
	// general-purpose redirect client.
	boundClientMaxRedirects = 4

	minimumBoundTLSVersion = tls.VersionTLS12
)

var (
	errInvalidBoundOrigin   = errors.New("invalid Nextcloud HTTPS origin")
	errInvalidNetworkPolicy = errors.New("invalid Nextcloud network policy")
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

// boundClientOptions supplies deterministic seams for policy transport tests.
// A nil resolver or dialer selects the system resolver or a net.Dialer.
type boundClientOptions struct {
	Resolver  safedial.Resolver
	Dialer    safedial.ContextDialer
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

	dialer := safedial.Dialer{Allowed: safedial.Public, Resolver: options.Resolver, Dialer: options.Dialer}
	if policy == networkPrivateLAN {
		dialer.Allowed = safedial.OwnNetwork
	}
	transport := newBoundTransport(baseURL, dialer, timeout, options.Preflight)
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

func newBoundTransport(baseURL *url.URL, dialer safedial.Dialer, timeout time.Duration, preflight func(context.Context) error) *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           boundDialContext(baseURL, dialer, preflight),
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

// boundDialContext keeps the connection pool to the configured host and port,
// whatever a later caller of the transport asks for.
func boundDialContext(baseURL *url.URL, dialer safedial.Dialer, preflight func(context.Context) error) func(context.Context, string, string) (net.Conn, error) {
	port := baseURL.Port()
	if port == "" {
		port = "443"
	}
	authority := net.JoinHostPort(baseURL.Hostname(), port)
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if !strings.EqualFold(address, authority) {
			return nil, safedial.ErrMalformed
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if preflight != nil {
			if err := preflight(ctx); err != nil {
				return nil, err
			}
		}
		return dialer.DialContext(ctx, network, address)
	}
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

func minDuration(first, second time.Duration) time.Duration {
	if first < second {
		return first
	}
	return second
}
