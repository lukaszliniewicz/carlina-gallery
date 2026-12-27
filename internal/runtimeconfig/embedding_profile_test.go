package runtimeconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

func testEmbeddingProfile() EmbeddingProfile {
	space := testSpace("custom", 1)
	return EmbeddingProfile{Key: "custom", Kind: search.ProviderOpenAIMultimodal, DisplayName: "Custom embedding",
		Endpoint: "http://127.0.0.1:8181", Spaces: []providers.SpaceConfig{{
			Key: space.Key, Version: space.Version, DisplayName: space.DisplayName, ModelID: space.ModelID,
			ModelRevision: space.ModelRevision, Dimension: space.Dimension, NativeDimension: space.NativeDimension,
			AdapterContract: "carlina-openai-multimodal-v1", Preprocessing: space.Preprocessing,
			AttestationText: space.AttestationText, AttestationSHA256: space.AttestationSHA256,
			AttestationImageSHA256: space.AttestationImageSHA256,
		}}}
}

func TestDecodeEmbeddingProfileClosedAndBounded(t *testing.T) {
	encoded, err := json.Marshal(testEmbeddingProfile())
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"api_key", "api_key_file", "credential_file", "credential_slot_id", "location"} {
		t.Run(field, func(t *testing.T) {
			raw := append([]byte(`{"`+field+`":"sensitive",`), encoded[1:]...)
			if _, err := DecodeEmbeddingProfile(raw); !errors.Is(err, ErrInvalidDocument) || strings.Contains(err.Error(), "sensitive") {
				t.Fatalf("unsafe field accepted or exposed: %v", err)
			}
		})
	}
	for _, raw := range [][]byte{append([]byte(`{"key":"ambiguous",`), encoded[1:]...), bytes.Replace(encoded, []byte(`"preprocessing":{`), []byte(`"preprocessing":{"duplicate":1,"duplicate":2,`), 1)} {
		if _, err := DecodeEmbeddingProfile(raw); !errors.Is(err, ErrInvalidDocument) {
			t.Fatalf("ambiguous profile accepted: %v", err)
		}
	}
	for _, raw := range [][]byte{nil, []byte("null"), []byte("[]"), append(append([]byte(nil), encoded...), []byte(" {}")...), []byte(strings.Repeat(" ", maximumEmbeddingProfileBytes+1))} {
		if _, err := DecodeEmbeddingProfile(raw); !errors.Is(err, ErrInvalidDocument) {
			t.Fatalf("invalid JSON: %v", err)
		}
	}
	for _, mutate := range []func(*EmbeddingProfile){
		func(p *EmbeddingProfile) { p.Kind = search.ProviderOpenCLIP },
		func(p *EmbeddingProfile) { p.Kind = "unrecognized" },
		func(p *EmbeddingProfile) { p.Spaces = nil },
		func(p *EmbeddingProfile) { p.Spaces = append(p.Spaces, p.Spaces[0]) },
		func(p *EmbeddingProfile) { p.Spaces[0].AdapterContract = "other" },
		func(p *EmbeddingProfile) { p.Spaces[0].AttestationImageSHA256 = "" },
	} {
		profile := testEmbeddingProfile()
		mutate(&profile)
		if _, err := NormalizeEmbeddingProfile(profile); !errors.Is(err, ErrInvalidDocument) {
			t.Fatalf("invalid profile: %v", err)
		}
	}
	unknownSpaceField := strings.Replace(string(encoded), `"model_id":`, `"api_key_file":"sensitive","model_id":`, 1)
	if _, err := DecodeEmbeddingProfile([]byte(unknownSpaceField)); !errors.Is(err, ErrInvalidDocument) {
		t.Fatalf("unknown space field: %v", err)
	}
}

func TestNormalizeEmbeddingProfileCanonicalAndDetached(t *testing.T) {
	for _, kind := range []search.ProviderKind{search.ProviderLlamaCPP, search.ProviderOpenAIMultimodal} {
		profile := testEmbeddingProfile()
		profile.Kind = kind
		profile.Key = " custom "
		profile.Endpoint += "/"
		profile.RequestTimeout = "60s"
		profile.Spaces[0].Preprocessing = json.RawMessage(`{"resize":224, "normalization":"model-default"}`)
		before, _ := json.Marshal(profile)
		normalized, err := NormalizeEmbeddingProfile(profile)
		if err != nil {
			t.Fatal(err)
		}
		if normalized.Key != "custom" || normalized.Endpoint != "http://127.0.0.1:8181" || normalized.RequestTimeout != "1m0s" || normalized.MaxImageBytes != 16<<20 {
			t.Fatalf("not normalized: %+v", normalized)
		}
		after, _ := json.Marshal(profile)
		if string(before) != string(after) {
			t.Fatal("input changed")
		}
		encoded, _ := json.Marshal(normalized)
		decoded, err := DecodeEmbeddingProfile(encoded)
		if err != nil || !reflect.DeepEqual(decoded, normalized) {
			t.Fatalf("noncanonical roundtrip: %v", err)
		}
	}
}
