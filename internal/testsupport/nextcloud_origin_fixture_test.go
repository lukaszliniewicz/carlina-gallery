package testsupport

import (
	"context"
	"errors"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

func TestEnsureNextcloudOriginPinRejectsNoncanonicalOrigin(t *testing.T) {
	for _, origin := range []string{
		"https://Cloud.Example.Test",
		"https://cloud.example.test/",
		"http://cloud.example.test",
		"https://cloud.example.test/path",
	} {
		t.Run(origin, func(t *testing.T) {
			_, err := EnsureNextcloudOriginPin(context.Background(), nil, origin)
			if !errors.Is(err, nextcloudorigin.ErrInvalid) {
				t.Fatalf("EnsureNextcloudOriginPin(%q) error = %v, want nextcloudorigin.ErrInvalid", origin, err)
			}
		})
	}
}

func TestEnsureNextcloudOriginPinRequiresTransaction(t *testing.T) {
	_, err := EnsureNextcloudOriginPin(context.Background(), nil, "https://cloud.example.test")
	if err == nil {
		t.Fatal("EnsureNextcloudOriginPin() error = nil, want missing transaction error")
	}
}

func TestEnsureNextcloudOriginActiveRejectsNoncanonicalOrigin(t *testing.T) {
	for _, origin := range []string{
		"https://Cloud.Example.Test",
		"https://cloud.example.test/",
		"http://cloud.example.test",
		"https://cloud.example.test/path",
	} {
		t.Run(origin, func(t *testing.T) {
			_, err := EnsureNextcloudOriginActive(context.Background(), nil, origin)
			if !errors.Is(err, nextcloudorigin.ErrInvalid) {
				t.Fatalf("EnsureNextcloudOriginActive(%q) error = %v, want nextcloudorigin.ErrInvalid", origin, err)
			}
		})
	}
}

func TestEnsureNextcloudOriginActiveRequiresTransaction(t *testing.T) {
	_, err := EnsureNextcloudOriginActive(context.Background(), nil, "https://cloud.example.test")
	if err == nil {
		t.Fatal("EnsureNextcloudOriginActive() error = nil, want missing transaction error")
	}
}

func TestActiveNextcloudOriginFixtureProofIsDeterministicAndHex(t *testing.T) {
	first := activeNextcloudOriginFixtureProof("https://cloud.example.test", "00000000-0000-4000-8000-000000000066")
	second := activeNextcloudOriginFixtureProof("https://cloud.example.test", "00000000-0000-4000-8000-000000000066")
	if first != second || len(first) != 64 {
		t.Fatalf("fixture proof = %q and %q, want identical 64-character values", first, second)
	}
	for _, character := range first {
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f')) {
			t.Fatalf("fixture proof contains non-lower-hex character %q", character)
		}
	}
}
