//go:build !linux

package setupapply

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"
)

func TestAdmitInitialReleaseFailsClosedOutsideLinuxWithInjectedTrust(t *testing.T) {
	plan, err := BuildInitialPlan(InitialOptions{
		PublicOrigin:      "https://gallery.example.test",
		ReleaseTrustKeyID: "release-test-key",
		ActiveKeyID:       "credential-test-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admitInitialReleaseWithTrust(context.Background(), plan, "/tmp/release", map[string]ed25519.PublicKey{"release-test-key": make(ed25519.PublicKey, ed25519.PublicKeySize)}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("non-Linux admission error = %v, want ErrUnsupported", err)
	}
	options := InitialOptions{PublicOrigin: "https://gallery.example.test", ActiveKeyID: "credential-test-key"}
	if _, _, err := buildInitialPlanFromAdmittedReleaseWithTrust(context.Background(), options, "/tmp/release", map[string]ed25519.PublicKey{"release-test-key": make(ed25519.PublicKey, ed25519.PublicKeySize)}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("non-Linux derived-plan admission error = %v, want ErrUnsupported", err)
	}
}
