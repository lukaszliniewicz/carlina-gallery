package nextcloud

import (
	"fmt"
	"net/http"
	"time"
)

// newLegacyClient exists only for package-local protocol tests which use HTTP
// test servers or path-mounted fixtures. Other code gets its clients from
// Servers, which only connects to the saved server.
func newLegacyClient(rawBaseURL string, timeout time.Duration) (*Client, error) {
	baseURL, err := canonicalURL(rawBaseURL)
	if err != nil {
		return nil, fmt.Errorf("Nextcloud base URL: %w", err)
	}
	if timeout < time.Second || timeout > 2*time.Minute {
		return nil, fmt.Errorf("Nextcloud request timeout must be between one second and two minutes")
	}
	client := &Client{baseURL: baseURL, userAgent: defaultUserAgent}
	client.httpClient = &http.Client{
		// A test server that closes also closes the idle connections of the
		// default transport, which other tests may be using.
		Transport: http.DefaultTransport.(*http.Transport).Clone(),
		Timeout:   timeout,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) >= 4 {
				return fmt.Errorf("too many Nextcloud redirects")
			}
			if !client.withinBasePath(request.URL) {
				return fmt.Errorf("Nextcloud redirect left the configured server path")
			}
			return nil
		},
	}
	client.listingClient = client.httpClient
	return client, nil
}
