package providers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProviderHTTPFailureStatusAndRedirectAreSafe(t *testing.T) {
	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetCalls.Add(1) }))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			w.Header().Set("Location", target.URL+"/private-location")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("private provider response"))
	}))
	defer server.Close()
	for _, test := range []struct {
		path, code string
		status     int
	}{{"/denied", "provider.authentication", 403}, {"/redirect", "provider.redirect_refused", 307}} {
		err := providerJSONRequest(context.Background(), newProviderHTTPClient(ProviderConfig{timeout: time.Second}), http.MethodGet, server.URL+test.path, "secret-token", nil, nil)
		var p *ProviderError
		if !errors.As(err, &p) || p.Code != test.code || p.HTTPStatus != test.status || !errors.Is(err, ErrProviderUnavailable) {
			t.Fatalf("status error=%v", err)
		}
		if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "secret") {
			t.Fatal("unsafe provider error")
		}
	}
	if targetCalls.Load() != 0 {
		t.Fatal("redirect target contacted")
	}
}
