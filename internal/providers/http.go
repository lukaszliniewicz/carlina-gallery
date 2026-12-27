package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

const maximumProviderResponseBytes = 4 << 20

const minimumBearerSecretBytes = 32

var (
	errProviderReferenceOversized  = errors.New("provider reference exceeds its size limit")
	errProviderReferenceChanged    = errors.New("provider reference changed while opening")
	errProviderReferenceNotRegular = errors.New("provider reference is not a regular file")
	errProviderReferenceOpen       = errors.New("open provider reference descriptor")
)

func newProviderHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: min(timeout, 10*time.Second), KeepAlive: 30 * time.Second}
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

func readSecretLine(path string) (string, error) {
	material, err := readProviderBearerFile(path)
	if err != nil {
		return "", err
	}
	defer clear(material)
	// Legacy file adapters still retain the bearer as a string for their
	// lifetime. New import and runtime paths use the byte-oriented APIs below
	// so this compatibility conversion cannot leak into either boundary.
	return string(material), nil
}

// readProviderBearerFile reads one protected legacy bearer file into mutable
// memory. The caller owns the returned buffer and must overwrite it. It is
// deliberately shared by the legacy importer and file-backed compatibility
// adapters so their protected-file and single-line semantics cannot drift.
//
// Errors intentionally omit the path and operating-system error text: those
// values are operator-local references and do not belong in logs or status
// surfaces.
func readProviderBearerFile(path string) ([]byte, error) {
	return readProviderBearerFileWithPermissions(path, 0o007)
}

// ReadManagedCPUBearerFile loads the installation-generated local service token.
// Its file may have only owner read/write permissions. The caller owns and must
// clear the returned buffer; no secret contents or path enter returned errors.
func ReadManagedCPUBearerFile(path string) ([]byte, error) {
	return readProviderBearerFileWithPermissions(path, 0o177)
}

func readProviderBearerFileWithPermissions(path string, forbidden os.FileMode) ([]byte, error) {
	return readProviderBearerFileWithMinimum(path, forbidden, minimumBearerSecretBytes)
}

func readProviderBearerFileWithMinimum(path string, forbidden os.FileMode, minimum int) ([]byte, error) {
	pathInfo, err := os.Lstat(path)
	if err != nil {
		return nil, errors.New("inspect provider secret reference")
	}
	if pathInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("provider secret reference must not be a symbolic link")
	}
	if !pathInfo.Mode().IsRegular() || pathInfo.Size() < 1 || pathInfo.Size() > 4096 || pathInfo.Mode().Perm()&forbidden != 0 {
		return nil, errors.New("provider secret reference must be a non-world-accessible regular file of at most 4096 bytes")
	}
	file, info, err := openProviderRegularReference(path, pathInfo)
	if err != nil {
		if errors.Is(err, errProviderReferenceNotRegular) {
			return nil, errors.New("provider secret reference must be a non-world-accessible regular file of at most 4096 bytes")
		}
		if errors.Is(err, errProviderReferenceChanged) {
			return nil, errors.New("provider secret reference changed while opening")
		}
		return nil, errors.New("open provider secret reference")
	}
	defer file.Close()
	if !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > 4096 || info.Mode().Perm()&forbidden != 0 {
		return nil, errors.New("provider secret reference must be a non-world-accessible regular file of at most 4096 bytes")
	}
	contents, err := readBoundedProviderContents(file, 4096)
	if err != nil {
		if errors.Is(err, errProviderReferenceOversized) {
			return nil, errors.New("provider secret reference exceeds its size limit")
		}
		return nil, errors.New("read provider secret reference")
	}
	normalized, err := normalizeBearerCredentialMaterialWithMinimum(contents, minimum)
	if err != nil {
		clear(contents)
		return nil, fmt.Errorf("provider secret reference must contain one line of at least %d bytes", minimum)
	}
	return normalized, nil
}

func readBoundedProviderContents(reader io.Reader, maximum int64) ([]byte, error) {
	contents, err := io.ReadAll(io.LimitReader(reader, maximum+1))
	if err != nil {
		clear(contents)
		return nil, err
	}
	if int64(len(contents)) > maximum {
		clear(contents)
		return nil, errProviderReferenceOversized
	}
	return contents, nil
}

func validateBearerSecret(secret string) error {
	if secret == "" {
		return fmt.Errorf("provider secret reference must contain one line of at least %d bytes", minimumBearerSecretBytes)
	}
	material := []byte(secret)
	defer clear(material)
	if _, err := normalizeBearerCredentialMaterial(material); err != nil {
		return fmt.Errorf("provider secret reference must contain one line of at least %d bytes", minimumBearerSecretBytes)
	}
	return nil
}

// normalizeBearerCredentialMaterial applies the exact single-line semantics
// used by protected bearer files to resolver-provided bytes. An absent slice
// is the explicit optional-bearer value for HTTP adapters; non-empty material
// is bounded before trimming so it cannot exceed the file-reader contract.
// The returned slice aliases material and must not outlive the caller's
// ownership of it.
func normalizeBearerCredentialMaterial(material []byte) ([]byte, error) {
	return normalizeBearerCredentialMaterialWithMinimum(material, minimumBearerSecretBytes)
}

func normalizeBearerCredentialMaterialWithMinimum(material []byte, minimum int) ([]byte, error) {
	if len(material) == 0 {
		return nil, nil
	}
	if len(material) > 4096 {
		return nil, fmt.Errorf("provider credential material exceeds its size limit")
	}
	normalized := bytes.TrimSpace(material)
	if len(normalized) < minimum || bytes.ContainsAny(normalized, "\r\n\x00") {
		return nil, fmt.Errorf("provider credential material must contain one line of at least %d bytes", minimum)
	}
	// Keep the canonical material at the beginning of its caller-owned buffer
	// and erase removed whitespace. This makes the file and in-memory paths
	// agree while allowing either owner to wipe the complete allocation.
	copy(material, normalized)
	clear(material[len(normalized):])
	material = material[:len(normalized)]
	return material, nil
}

func bearerCredentialIdentity(config ProviderConfig, bearer string) string {
	material := []byte(bearer)
	defer clear(material)
	return bearerCredentialIdentityBytes(config, material)
}

func bearerCredentialIdentityBytes(config ProviderConfig, bearer []byte) string {
	return privateCredentialIdentity("api-bearer:"+string(config.Kind), bearer)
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
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return &ProviderError{Code: "provider.timeout", Retryable: true, Err: err}
		}
		return &ProviderError{Code: "provider.unavailable", Retryable: true, Err: ErrProviderUnavailable}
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

func clear(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
