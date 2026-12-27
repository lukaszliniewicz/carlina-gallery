package providers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestHTTPRejectionHintsAreClosedAndRedacted(t *testing.T) {
	body := `{"error":{"status":"INVALID_ARGUMENT","message":"private-credential private-project Unsupported responseMimeType; use responseFormat","details":[{"fieldViolations":[{"field":"generation_config.response_mime_type","description":"private-secret"}]}]}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	err := providerJSONRequest(context.Background(), newProviderHTTPClient(ProviderConfig{timeout: time.Second}), http.MethodGet, server.URL, "secret-token", nil, nil)
	var p *ProviderError
	if !errors.As(err, &p) || p.Code != "provider.request_rejected" || p.HTTPStatus != 400 {
		t.Fatalf("provider error mismatch")
	}
	status, hints := p.RejectionHints()
	if status != "INVALID_ARGUMENT" || !reflect.DeepEqual(hints, []string{"responseFormat", "responseMimeType"}) {
		t.Fatalf("unexpected safe hints: %s %v", status, hints)
	}
	if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "secret") {
		t.Fatal("response leaked via error")
	}
	hints[0] = "forged"
	_, again := p.RejectionHints()
	if again[0] != "responseFormat" {
		t.Fatal("getter shared mutable state")
	}
}
func TestRejectionHintsMalformedOversizedAndStatusWhitelist(t *testing.T) {
	tests := []struct {
		body   string
		status string
		hints  []string
	}{
		{`not-json`, "", nil}, {`{"error":{"status":"UNKNOWN_SECRET","message":"quota"}}`, "", []string{"quota"}},
		{`{"error":{"status":"NOT_FOUND","message":"schema too complex"}}`, "NOT_FOUND", []string{"schemaComplexity"}},
	}
	for _, test := range tests {
		status, hints := rejectionHints([]byte(test.body))
		if status != test.status || !reflect.DeepEqual(hints, test.hints) {
			t.Fatalf("safe projection mismatch")
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"error":{"status":"INVALID_ARGUMENT","message":"quota`+strings.Repeat("x", 65536)+`"}}`)
	}))
	defer server.Close()
	err := providerJSONRequest(context.Background(), newProviderHTTPClient(ProviderConfig{timeout: time.Second}), http.MethodGet, server.URL, "", nil, nil)
	var p *ProviderError
	if !errors.As(err, &p) {
		t.Fatal("missing provider error")
	}
	status, hints := p.RejectionHints()
	if status != "" || len(hints) != 0 {
		t.Fatal("oversized error produced hints")
	}
}
