package runtimeconfig

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

func TestCanonicalizeDocumentSortsProvidersAndSpaces(t *testing.T) {
	t.Parallel()
	first := testDocument()
	second := testDocument()
	first.Providers[0], first.Providers[1] = first.Providers[1], first.Providers[0]
	first.Providers[0].Spaces[0], first.Providers[0].Spaces[1] = first.Providers[0].Spaces[1], first.Providers[0].Spaces[0]
	first.Providers[0].RequestTimeout = "1m"

	firstCanonical, err := CanonicalizeDocument(first)
	if err != nil {
		t.Fatal(err)
	}
	secondCanonical, err := CanonicalizeDocument(second)
	if err != nil {
		t.Fatal(err)
	}
	if firstCanonical.Digest() != secondCanonical.Digest() || string(firstCanonical.JSON()) != string(secondCanonical.JSON()) {
		t.Fatalf("canonical documents differ:\nfirst=%s\nsecond=%s", firstCanonical.JSON(), secondCanonical.JSON())
	}
	decoded, err := DecodeDocument(firstCanonical.JSON())
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Providers[0].Key != "alpha" || decoded.Providers[0].Spaces[0].Key != "image" || decoded.Providers[0].Spaces[1].Key != "text" {
		t.Fatalf("decoded document was not sorted: %#v", decoded)
	}
}

func TestDecodeDocumentRejectsDomainUnknownFieldsAndTrailingValues(t *testing.T) {
	t.Parallel()
	canonical, err := CanonicalizeDocument(testDocument())
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(canonical.JSON(), &value); err != nil {
		t.Fatal(err)
	}
	value["unexpected"] = true
	unknown, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeDocument(unknown); err == nil {
		t.Fatal("DecodeDocument accepted an unknown field")
	}
	value = map[string]any{}
	if err := json.Unmarshal(canonical.JSON(), &value); err != nil {
		t.Fatal(err)
	}
	value["domain"] = "carlina.embedding-runtime.v999"
	unsupported, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeDocument(unsupported); err == nil {
		t.Fatal("DecodeDocument accepted an unsupported domain")
	}
	if _, err := DecodeDocument(append(canonical.JSON(), []byte(" {}")...)); err == nil {
		t.Fatal("DecodeDocument accepted a second JSON object")
	}
}

func TestSafetySensitiveFormattingAndJSONAreRedacted(t *testing.T) {
	t.Parallel()
	const secret = "bearer-that-must-not-escape"
	const hostPath = "/private/operator/credential.txt"
	document := testDocument()
	documentFormatted := fmt.Sprintf("%#v", document)
	documentJSON, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := Snapshot{
		ActivationGeneration: 9,
		RevisionID:           "11111111-1111-4111-8111-111111111111",
		RuntimeDigest:        strings.Repeat("a", 64),
		DefinitionSetDigest:  strings.Repeat("b", 64),
	}
	snapshotFormatted := fmt.Sprintf("%#v", snapshot)
	snapshotJSON, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"document formatting": documentFormatted,
		"document JSON":       string(documentJSON),
		"snapshot formatting": snapshotFormatted,
		"snapshot JSON":       string(snapshotJSON),
	} {
		if strings.Contains(value, secret) || strings.Contains(value, hostPath) ||
			strings.Contains(value, "credential_file") || strings.Contains(value, "api_key_file") ||
			strings.Contains(value, "Registry:") && !strings.Contains(value, "Registry:<redacted>") {
			t.Fatalf("%s disclosed a protected runtime fact: %s", name, value)
		}
	}
	if strings.Contains(string(snapshotJSON), "registry") {
		t.Fatalf("snapshot JSON exposed registry: %s", snapshotJSON)
	}
}

func testDocument() Document {
	return Document{
		Domain: DocumentDomain, SchemaVersion: SchemaVersion,
		Providers: []Provider{
			{
				Key: "zeta", Kind: search.ProviderOpenCLIP, DisplayName: "Zeta",
				Endpoint: "https://zeta.example", RequestTimeout: "60s", MaxImageBytes: 1 << 20,
				CredentialSlotID: "22222222-2222-4222-8222-222222222222",
				Spaces:           []Space{testSpace("text", 2), testSpace("image", 1)},
			},
			{
				Key: "alpha", Kind: search.ProviderLlamaCPP, DisplayName: "Alpha",
				Endpoint: "https://127.0.0.1:18097", RequestTimeout: "60s", MaxImageBytes: 1 << 20,
				CredentialSlotID: "11111111-1111-4111-8111-111111111111",
				Spaces:           []Space{testSpace("text", 1), testSpace("image", 1)},
			},
		},
	}
}

func testSpace(key string, version int) Space {
	return Space{
		Key: key, Version: version, DisplayName: key + " space", ModelID: "model", ModelRevision: "revision",
		Dimension: 128, NativeDimension: 128, AdapterContract: "contract",
		Preprocessing:  json.RawMessage(`{"normalization":"model-default","resize":224}`),
		InputRecipeKey: "catalogue", InputFormatKey: "jpeg",
		AttestationText: "runtimeconfig test attestation", AttestationSHA256: strings.Repeat("a", 64),
		AttestationImageSHA256: strings.Repeat("b", 64),
	}
}
