package nextcloud

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/safedial"
)

const (
	// boundClientMaxRedirects is deliberately small: a Nextcloud server may
	// select a different path, but it may not turn the connector into a
	// general-purpose redirect client.
	boundClientMaxRedirects = 4
)

// boundClientOptions replaces parts of the transport in tests. Preflight, if
// set, has to agree to every request and every new connection.
type boundClientOptions struct {
	Resolver  safedial.Resolver
	Dialer    safedial.ContextDialer
	RootCAs   *x509.CertPool
	Preflight func(context.Context) error
}

// newBoundClient makes a client that only ever talks to one server, at addresses
// that its setting allows. It does not contact the server yet.
func newBoundClient(server nextcloudsettings.Server, timeout time.Duration, options boundClientOptions) (*Client, error) {
	server, err := server.Normalized()
	if err != nil {
		return nil, err
	}
	if timeout < time.Second || timeout > 2*time.Minute {
		return nil, fmt.Errorf("nextcloud request timeout must be between one second and two minutes")
	}
	baseURL, err := url.Parse(server.URL)
	if err != nil {
		return nil, nextcloudsettings.ErrInvalidAddress
	}

	dialer := safedial.Dialer{Allowed: safedial.Public, Resolver: options.Resolver, Dialer: options.Dialer}
	if server.OwnNetwork {
		dialer.Allowed = safedial.OwnNetwork
	}
	newHTTPClient := func(timeout, headerTimeout time.Duration) *http.Client {
		transport := newBoundTransport(baseURL, dialer, timeout, headerTimeout, options)
		var roundTripper http.RoundTripper = transport
		if options.Preflight != nil {
			roundTripper = preflightRoundTripper{Transport: transport, preflight: options.Preflight}
		}
		return &http.Client{
			Timeout:   timeout,
			Transport: roundTripper,
			CheckRedirect: func(request *http.Request, via []*http.Request) error {
				if len(via) >= boundClientMaxRedirects {
					return fmt.Errorf("too many nextcloud redirects")
				}
				if !belongsToServer(baseURL, request.URL) {
					return fmt.Errorf("nextcloud redirect left the configured server")
				}
				return nil
			},
		}
	}
	return &Client{
		baseURL: baseURL, userAgent: defaultUserAgent,
		httpClient:    newHTTPClient(timeout, minDuration(timeout, 30*time.Second)),
		listingClient: newHTTPClient(DAVListingTimeout, DAVListingTimeout),
	}, nil
}

func (client *Client) closeIdleConnections() {
	client.httpClient.CloseIdleConnections()
	client.listingClient.CloseIdleConnections()
}

func newBoundTransport(baseURL *url.URL, dialer safedial.Dialer, timeout, headerTimeout time.Duration, options boundClientOptions) *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           boundDialContext(baseURL, dialer, options.Preflight),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   minDuration(timeout, 10*time.Second),
		ResponseHeaderTimeout: headerTimeout,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    options.RootCAs,
		},
	}
}

// preflightRoundTripper makes the check of the setting part of every logical HTTP
// request. The dialer below repeats it for every physical connection, because
// a pooled transport is free to dial after a request has started.
type preflightRoundTripper struct {
	*http.Transport
	preflight func(context.Context) error
}

func (roundTripper preflightRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if request == nil || request.Context() == nil {
		return nil, errors.New("nextcloud request requires a context")
	}
	if err := roundTripper.preflight(request.Context()); err != nil {
		return nil, err
	}
	return roundTripper.Transport.RoundTrip(request)
}

// boundDialContext keeps the connection pool to the configured host and port,
// whatever a later caller of the transport asks for.
func boundDialContext(baseURL *url.URL, dialer safedial.Dialer, preflight func(context.Context) error) func(context.Context, string, string) (net.Conn, error) {
	port := baseURL.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[baseURL.Scheme]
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

// belongsToServer says whether a request may go to an address with the password that
// it carries. Another folder of the same server can be another program.
func belongsToServer(baseURL, candidate *url.URL) bool {
	if baseURL == nil || candidate == nil || candidate.Host == "" || candidate.User != nil ||
		candidate.Opaque != "" || candidate.Fragment != "" || candidate.ForceQuery ||
		!strings.EqualFold(candidate.Scheme, baseURL.Scheme) {
		return false
	}
	address, err := nextcloudsettings.NormalizeAddress(baseURL.Scheme + "://" + candidate.Host)
	return err == nil && address == baseURL.Scheme+"://"+baseURL.Host && inFolder(baseURL.Path, candidate.Path)
}

func inFolder(folder, path string) bool {
	return folder == "" || path == folder || strings.HasPrefix(path, folder+"/") && !slices.Contains(strings.Split(path, "/"), "..")
}

func minDuration(first, second time.Duration) time.Duration {
	if first < second {
		return first
	}
	return second
}
