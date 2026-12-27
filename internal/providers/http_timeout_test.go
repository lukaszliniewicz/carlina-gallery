package providers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestProviderHTTPClientPreservesConfiguredInferenceDeadline(t *testing.T) {
	for _, timeout := range []time.Duration{time.Second, 30 * time.Second, 60 * time.Second, 120 * time.Second} {
		client := newProviderHTTPClient(timeout)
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
	client := newProviderHTTPClient(120 * time.Second)
	t.Cleanup(client.CloseIdleConnections)
	response, err := client.Do(request)
	if response != nil {
		response.Body.Close()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("inference wait ignored the shorter call deadline: %v", err)
	}
}
