package providers

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/safedial"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

const maximumProviderResponseBytes = 4 << 20

// newProviderHTTPClient connects to one provider. Encrypted connections may go
// anywhere. Plain HTTP stays on this machine and its own networks, or anybody on
// the way could read the photos and the key.
func newProviderHTTPClient(config ProviderConfig) *http.Client {
	timeout := config.timeout
	// Google's fixed addresses, for which there is no endpoint, are encrypted too.
	encrypted := config.Endpoint == "" || strings.HasPrefix(config.Endpoint, "https://")
	dialer := safedial.Dialer{Allowed: func(address netip.Addr) bool {
		return encrypted || address.IsLoopback() || safedial.OwnNetwork(address)
	}}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        16,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
			// Non-streaming generation may legitimately compute before sending
			// headers. The configured whole-request deadline remains the bound.
			ResponseHeaderTimeout: timeout,
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("embedding provider redirects are disabled")
		},
	}
}

// bearerCredential reads the optional key of an HTTP provider. The returned
// string stays in the adapter; the bytes stay with the caller, who clears them.
func bearerCredential(kind search.ProviderKind, credential []byte) (bearer, identity string, err error) {
	material := bytes.TrimSpace(credential)
	if len(credential) > 4096 || bytes.ContainsAny(material, "\r\n\x00") {
		return "", "", fmt.Errorf("%w: it must be one line of at most 4096 bytes", ErrInvalidCredential)
	}
	return string(material), privateCredentialIdentity("api-bearer:"+string(kind), material), nil
}

// transportError says why there was no answer. All of these can pass without a
// change to the photo, so none of them ends its work for good.
func transportError(err error) error {
	code, cause := "provider.unavailable", ErrProviderUnavailable
	var certificate *tls.CertificateVerificationError
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		code, cause = "provider.timeout", err
	case errors.Is(err, safedial.ErrRefused):
		code = "provider.insecure_address"
	case errors.As(err, &certificate):
		code = "provider.certificate"
	}
	return &ProviderError{Code: code, Retryable: true, Err: cause}
}

func providerJSONRequest(ctx context.Context, client *http.Client, method, endpoint,
	bearer string, requestBody any, responseBody any,
) error {
	return providerJSONRequestWithLimit(ctx, client, method, endpoint, bearer,
		requestBody, responseBody, maximumProviderResponseBytes)
}

func providerJSONRequestWithLimit(ctx context.Context, client *http.Client, method, endpoint,
	bearer string, requestBody any, responseBody any, maximumResponseBytes int64,
) error {
	return providerJSONRequestWithLimitAndAuthorize(ctx, client, method, endpoint, bearer,
		requestBody, responseBody, maximumResponseBytes, nil)
}

func providerJSONRequestWithLimitAndAuthorize(ctx context.Context, client *http.Client, method, endpoint,
	bearer string, requestBody any, responseBody any, maximumResponseBytes int64,
	authorizeEgress func(context.Context) error,
) error {
	if maximumResponseBytes < 1 {
		return &ProviderError{Code: "provider.request_invalid", Retryable: false, Err: ErrProviderResponse}
	}
	var body io.Reader
	if requestBody != nil {
		encoded, err := json.Marshal(requestBody)
		if err != nil {
			return &ProviderError{Code: "provider.request_invalid", Retryable: false, Err: ErrProviderResponse}
		}
		body = bytes.NewReader(encoded)
		defer clear(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return &ProviderError{Code: "provider.request_invalid", Retryable: false, Err: ErrProviderResponse}
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "carlina-gallery-embedding/1")
	if requestBody != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	if authorizeEgress != nil {
		if err := authorizeEgress(ctx); err != nil {
			return err
		}
	}
	if err := authorizeEmbeddingEgress(ctx); err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		if response != nil && response.StatusCode >= 300 && response.StatusCode <= 399 {
			if response.Body != nil {
				_ = response.Body.Close()
			}
			return &ProviderError{Code: "provider.redirect_refused", HTTPStatus: response.StatusCode, Err: ErrProviderUnavailable}
		}
		return transportError(err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 64<<10))
		var googleStatus string
		var parameterHints []string
		if readErr == nil && len(body) < 64<<10 {
			googleStatus, parameterHints = rejectionHints(body)
		}
		clear(body)
		retryable := response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500
		code := "provider.request_rejected"
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
			code = "provider.authentication"
		}
		if response.StatusCode == http.StatusTooManyRequests {
			code = "provider.rate_limited"
		}
		if response.StatusCode >= 500 {
			code = "provider.remote_error"
		}
		return &ProviderError{Code: code, HTTPStatus: response.StatusCode, Retryable: retryable, Err: ErrProviderUnavailable, googleStatus: googleStatus, parameterHints: parameterHints}
	}
	responseBytes, err := io.ReadAll(io.LimitReader(response.Body, maximumResponseBytes+1))
	if err != nil {
		clear(responseBytes)
		return &ProviderError{Code: "provider.response_invalid", Retryable: false, Err: ErrProviderResponse}
	}
	defer clear(responseBytes)
	if int64(len(responseBytes)) > maximumResponseBytes {
		return &ProviderError{Code: "provider.response_oversized", Retryable: false, Err: ErrProviderResponse}
	}
	decoder := json.NewDecoder(bytes.NewReader(responseBytes))
	if err := decoder.Decode(responseBody); err != nil {
		return &ProviderError{Code: "provider.response_invalid", Retryable: false, Err: ErrProviderResponse}
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return &ProviderError{Code: "provider.response_oversized", Retryable: false, Err: ErrProviderResponse}
	}
	return nil
}
