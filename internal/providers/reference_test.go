package providers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

// The same model on another processor rounds differently. Its answers are
// close to those of the connection, not equal to them.
func TestAProviderIsRecognisedByAnswersThatAreClose(t *testing.T) {
	t.Parallel()
	// drift is added to every answer; swapped stands for another model.
	var drift atomic.Int64
	var swapped atomic.Bool
	builtin, _ := Builtin(search.ProviderOpenCLIP)
	known := builtin.Spaces[0]
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		if request.URL.Path == "/v1/models" {
			_ = json.NewEncoder(writer).Encode(map[string]any{"models": []any{map[string]any{
				"id": known.ModelID, "revision": known.ModelRevision, "dimension": known.Dimension,
			}}})
			return
		}
		var payload openCLIPEmbeddingRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil || len(payload.Input) != 1 {
			http.Error(writer, "bad request", http.StatusBadRequest)
			return
		}
		contrast, _ := contrastAttestationImagePNG()
		vector := testVector(known.Dimension, 3, 4)
		if payload.Input[0].Type == "image" {
			vector = testVector(known.Dimension, 5, 12)
			if payload.Input[0].Data == base64.StdEncoding.EncodeToString(contrast) {
				vector = testVector(known.Dimension, 12, -5)
			}
		}
		vector[2] = float32(drift.Load()) / 1000
		if swapped.Load() {
			vector[0], vector[3] = 0, vector[0]
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"model": known.ModelID, "revision": known.ModelRevision, "dimension": known.Dimension,
			"data": []any{map[string]any{"index": 0, "embedding": vector}},
		})
	}))
	defer server.Close()

	config := builtin
	config.Endpoint = server.URL
	digest, err := DefinitionDigest(config.Kind, known)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := Verify(context.Background(), config, nil)
	if err != nil || saved.Spaces[0].Reference == nil {
		t.Fatalf("Verify() = %+v, %v", saved.Spaces, err)
	}
	if after, err := DefinitionDigest(saved.Kind, saved.Spaces[0]); err != nil || after != digest {
		t.Fatalf("the reference changes the identity of the vectors: %v", err)
	}
	probe := func() string {
		registry, space := testRegistryAndSpace(t, saved, "")
		return registry.Probe(context.Background(), space).Code
	}
	drift.Store(20)
	if got := probe(); got != "ok" {
		t.Fatalf("answers that are close: %s", got)
	}
	if _, err := Verify(context.Background(), saved, nil); err != nil {
		t.Fatalf("Verify() of answers that are close = %v", err)
	}
	drift.Store(0)
	swapped.Store(true)
	if got := probe(); got != "provider.attestation_mismatch" {
		t.Fatalf("another model: %s", got)
	}
	if _, err := Verify(context.Background(), saved, nil); ErrorCode(err) != "provider.attestation_mismatch" {
		t.Fatalf("Verify() of another model = %v", err)
	}
}
