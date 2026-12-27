package runtimeconfig

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

func TestAppendBrowserEmbeddingPreservesBaseAndRefusesCollisions(t *testing.T) {
	cpu, err := initialBrowserRuntimeCPUDocument("11111111-1111-4111-8111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	before, err := DecodeDocument(cpu.JSON())
	if err != nil {
		t.Fatal(err)
	}
	profile := testEmbeddingProfile()
	added, err := appendBrowserEmbeddingDocument(settings.RuntimeRevision{Document: cpu.JSON()}, "22222222-2222-4222-8222-222222222222", profile)
	if err != nil {
		t.Fatal(err)
	}
	after, err := DecodeDocument(added.JSON())
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Providers) != 2 {
		t.Fatalf("providers: %d", len(after.Providers))
	}
	found := false
	for _, p := range after.Providers {
		if p.Key == before.Providers[0].Key {
			found = true
			if !reflect.DeepEqual(p, before.Providers[0]) {
				t.Fatal("CPU changed")
			}
		}
	}
	if !found {
		t.Fatal("CPU missing")
	}
	if _, err := appendBrowserEmbeddingDocument(settings.RuntimeRevision{Document: added.JSON()}, "33333333-3333-4333-8333-333333333333", profile); !errors.Is(err, settings.ErrConflict) {
		t.Fatalf("duplicate key: %v", err)
	}
	if _, err := appendBrowserEmbeddingDocument(settings.RuntimeRevision{Document: cpu.JSON()}, before.Providers[0].CredentialSlotID, profile); !errors.Is(err, settings.ErrConflict) {
		t.Fatalf("slot collision: %v", err)
	}
	full := before
	for i := 1; i < 32; i++ {
		p := before.Providers[0]
		p.Key = fmt.Sprintf("cpu-%d", i)
		p.CredentialSlotID = fmt.Sprintf("%08d-1111-4111-8111-111111111111", i)
		full.Providers = append(full.Providers, p)
	}
	canonical, err := CanonicalizeDocument(full)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appendBrowserEmbeddingDocument(settings.RuntimeRevision{Document: canonical.JSON()}, "33333333-3333-4333-8333-333333333333", profile); !errors.Is(err, settings.ErrConflict) {
		t.Fatalf("limit: %v", err)
	}
}

func TestBrowserEmbeddingInputRedactionAndWipe(t *testing.T) {
	credential := []byte("secret-value")
	input := BrowserAddEmbeddingInput{Credential: credential}
	for _, formatted := range []string{fmt.Sprintf("%v", input), fmt.Sprintf("%#v", input)} {
		if strings.Contains(formatted, "secret-value") {
			t.Fatal("secret leaked")
		}
	}
	_, err := (*Service)(nil).StageBrowserEmbedding(context.Background(), "", "", input, "")
	if !errors.Is(err, ErrBrowserStageFailed) {
		t.Fatal(err)
	}
	for _, b := range credential {
		if b != 0 {
			t.Fatal("credential not wiped")
		}
	}
}

func TestBrowserEmbeddingEnrollmentRequiresLiteralLoopback(t *testing.T) {
	for _, endpoint := range []string{"https://remote.example", "https://192.168.1.2", "http://localhost:18098"} {
		profile := testEmbeddingProfile()
		profile.Endpoint = endpoint
		if _, err := NormalizeEmbeddingProfile(profile); err == nil {
			t.Fatalf("nonliteral/remote endpoint accepted: %s", endpoint)
		}
	}
	for _, endpoint := range []string{"http://127.0.0.1:18098", "http://[::1]:18098"} {
		profile := testEmbeddingProfile()
		profile.Endpoint = endpoint
		if _, err := NormalizeEmbeddingProfile(profile); err != nil {
			t.Fatalf("literal loopback refused: %s", endpoint)
		}
	}
}
