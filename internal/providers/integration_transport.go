//go:build integration

package providers

import (
	"errors"
	"net/http"
)

// SetIntegrationHTTPTransport substitutes transport only for a fresh registry
// in integration tests. It is absent from normal builds.
func SetIntegrationHTTPTransport(registry *Registry, transport http.RoundTripper) error {
	if registry == nil || transport == nil {
		return errors.New("integration registry and transport required")
	}
	found := false
	for _, runtime := range registry.providers {
		vertex, ok := runtime.adapter.(*vertexAdapter)
		if !ok {
			continue
		}
		client := *vertex.client
		client.Transport = transport
		vertex.client = &client
		found = true
	}
	if !found {
		return errors.New("integration registry has no Vertex provider")
	}
	return nil
}
