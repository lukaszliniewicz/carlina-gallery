package providers

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

func TestProviderHTTPClientPreservesConfiguredInferenceDeadline(t *testing.T) {
	for _, timeout := range []time.Duration{time.Second, 30 * time.Second, 60 * time.Second, 120 * time.Second} {
		client := newProviderHTTPClient(ProviderConfig{timeout: timeout})
		transport := client.Transport.(*http.Transport)
		if client.Timeout != timeout || transport.ResponseHeaderTimeout != timeout {
			t.Fatalf("configured inference deadline %s was shortened: request=%s headers=%s", timeout, client.Timeout, transport.ResponseHeaderTimeout)
		}
		client.CloseIdleConnections()
	}
}

func TestProviderHTTPClientInferenceWaitStillHonorsCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		<-request.Context().Done()
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := newProviderHTTPClient(ProviderConfig{timeout: 120 * time.Second})
	t.Cleanup(client.CloseIdleConnections)
	response, err := client.Do(request)
	if response != nil {
		response.Body.Close()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("inference wait ignored the shorter call deadline: %v", err)
	}
}

func TestProviderHTTPClientDoesNotFollowRedirectsWithAuthorization(t *testing.T) {
	t.Parallel()

	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetCalls.Add(1)
	}))
	t.Cleanup(target.Close)

	redirect := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Location", target.URL)
		writer.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)

	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, redirect.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+"secret")
	response, err := newProviderHTTPClient(ProviderConfig{timeout: time.Second}).Do(request)
	if response != nil {
		response.Body.Close()
	}
	if err == nil || targetCalls.Load() != 0 {
		t.Fatalf("provider redirect error=%t target_calls=%d, want error and zero follow-up requests", err != nil, targetCalls.Load())
	}
}

func TestPlainHTTPStaysOnTheOwnNetworks(t *testing.T) {
	t.Parallel()
	for endpoint, want := range map[string]string{
		"http://203.0.113.10:8096":  "provider.insecure_address",
		"http://[2001:db8::1]:8096": "provider.insecure_address",
		"HTTP://203.0.113.10":       "provider.insecure_address",
		"http://169.254.169.254":    "provider.insecure_address",
		"http://127.0.0.1:1":        "provider.unavailable",
	} {
		config, err := testProvider(endpoint, search.ProviderOpenAIMultimodal).Normalize()
		if err != nil {
			t.Fatal(err)
		}
		err = providerJSONRequest(context.Background(), newProviderHTTPClient(config), http.MethodGet, config.Endpoint, "secret", nil, nil)
		var failed *ProviderError
		if !errors.As(err, &failed) || failed.Code != want || !failed.Retryable {
			t.Errorf("%s: %#v, want %s", endpoint, err, want)
		}
	}
}

func TestACertificateThatDoesNotFitIsNamed(t *testing.T) {
	t.Parallel()
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a request reached a server with an unknown certificate")
	}))
	defer server.Close()
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	config, err := testProvider(server.URL, search.ProviderOpenAIMultimodal).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	err = providerJSONRequest(context.Background(), newProviderHTTPClient(config), http.MethodGet, config.Endpoint, "secret", nil, nil)
	if ErrorCode(err) != "provider.certificate" {
		t.Fatalf("error = %#v", err)
	}
}
