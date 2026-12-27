package credentialpurpose

import (
	"math"
	"strings"
	"testing"
)

const validUUID = "018f0c6e-6e55-7c68-91cc-9f50c5f09ba8"

var (
	_ func(string, int64) (string, error)                 = RuntimeMaterial
	_ func(string) (string, error)                        = NextcloudFlow
	_ func(string) (string, error)                        = NextcloudOriginValidationFlow
	_ func(string) (string, error)                        = NextcloudConnector
	_ func(string) (string, error)                        = NextcloudCleanup
	_ func(string, int64, string) (string, error)         = GenerationAttestation
	_ func(string, int64, string) (string, error)         = RestoreProof
	_ func(string, string, int64, string) (string, error) = BackupManifest
)

func TestConstructorsReturnExactPurposes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		got  func() (string, error)
		want string
	}{
		{
			name: "runtime material",
			got:  func() (string, error) { return RuntimeMaterial(validUUID, 1) },
			want: "runtime-secret:018f0c6e-6e55-7c68-91cc-9f50c5f09ba8:material:1",
		},
		{
			name: "Nextcloud flow",
			got:  func() (string, error) { return NextcloudFlow(validUUID) },
			want: "nextcloud:flow:018f0c6e-6e55-7c68-91cc-9f50c5f09ba8:poll_token",
		},
		{
			name: "Nextcloud origin validation flow",
			got:  func() (string, error) { return NextcloudOriginValidationFlow(validUUID) },
			want: "nextcloud:origin-validation:018f0c6e-6e55-7c68-91cc-9f50c5f09ba8:flow",
		},
		{
			name: "Nextcloud connector",
			got:  func() (string, error) { return NextcloudConnector(validUUID) },
			want: "nextcloud:connector:018f0c6e-6e55-7c68-91cc-9f50c5f09ba8:app_password",
		},
		{
			name: "Nextcloud cleanup",
			got:  func() (string, error) { return NextcloudCleanup(validUUID) },
			want: "nextcloud:cleanup:018f0c6e-6e55-7c68-91cc-9f50c5f09ba8:app_password",
		},
		{
			name: "generation attestation",
			got:  func() (string, error) { return GenerationAttestation(validUUID, math.MaxInt64, "key.v1_2026-08") },
			want: "credential-key:attestation:018f0c6e-6e55-7c68-91cc-9f50c5f09ba8:generation:9223372036854775807:active:key.v1_2026-08",
		},
		{
			name: "restore proof",
			got:  func() (string, error) { return RestoreProof(validUUID, 1, "active-key") },
			want: "credential-key:restore-proof:018f0c6e-6e55-7c68-91cc-9f50c5f09ba8:generation:1:active:active-key",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := test.got()
			if err != nil {
				t.Fatalf("constructor error = %v", err)
			}
			if got != test.want {
				t.Errorf("purpose = %q, want %q", got, test.want)
			}
		})
	}
}

func TestConstructorsRejectInvalidIdentifiersAndBounds(t *testing.T) {
	t.Parallel()

	invalidUUIDs := []string{
		"",
		"018F0C6E-6E55-7C68-91CC-9F50C5F09BA8",
		"018f0c6e-6e55-0c68-91cc-9f50c5f09ba8",
		"018f0c6e-6e55-7c68-71cc-9f50c5f09ba8",
		"018f0c6e-6e55-7c68-91cc-9f50c5f09ba",
		" 018f0c6e-6e55-7c68-91cc-9f50c5f09ba8",
	}
	for _, identifier := range invalidUUIDs {
		if _, err := RuntimeMaterial(identifier, 1); err == nil {
			t.Errorf("RuntimeMaterial(%q, 1) error = nil", identifier)
		}
		if _, err := NextcloudFlow(identifier); err == nil {
			t.Errorf("NextcloudFlow(%q) error = nil", identifier)
		}
		if _, err := NextcloudOriginValidationFlow(identifier); err == nil {
			t.Errorf("NextcloudOriginValidationFlow(%q) error = nil", identifier)
		}
		if _, err := NextcloudConnector(identifier); err == nil {
			t.Errorf("NextcloudConnector(%q) error = nil", identifier)
		}
		if _, err := NextcloudCleanup(identifier); err == nil {
			t.Errorf("NextcloudCleanup(%q) error = nil", identifier)
		}
		if _, err := GenerationAttestation(identifier, 1, "active-key"); err == nil {
			t.Errorf("GenerationAttestation(%q, 1, active-key) error = nil", identifier)
		}
		if _, err := RestoreProof(identifier, 1, "active-key"); err == nil {
			t.Errorf("RestoreProof(%q, 1, active-key) error = nil", identifier)
		}
	}

	for _, version := range []int64{math.MinInt64, -1, 0} {
		if _, err := RuntimeMaterial(validUUID, version); err == nil {
			t.Errorf("RuntimeMaterial(valid UUID, %d) error = nil", version)
		}
		if _, err := GenerationAttestation(validUUID, version, "active-key"); err == nil {
			t.Errorf("GenerationAttestation(valid UUID, %d, active-key) error = nil", version)
		}
		if _, err := RestoreProof(validUUID, version, "active-key"); err == nil {
			t.Errorf("RestoreProof(valid UUID, %d, active-key) error = nil", version)
		}
	}

	for _, keyID := range []string{"", "Active-key", "active key", "1active", strings.Repeat("a", 101)} {
		if _, err := GenerationAttestation(validUUID, 1, keyID); err == nil {
			t.Errorf("GenerationAttestation(valid UUID, 1, %q) error = nil", keyID)
		}
		if _, err := RestoreProof(validUUID, 1, keyID); err == nil {
			t.Errorf("RestoreProof(valid UUID, 1, %q) error = nil", keyID)
		}
	}
}

func TestCredentialKeyPurposesAcceptSchemaBoundaries(t *testing.T) {
	t.Parallel()

	for _, keyID := range []string{"a", strings.Repeat("z", 100)} {
		if _, err := GenerationAttestation(validUUID, 1, keyID); err != nil {
			t.Errorf("GenerationAttestation(valid UUID, 1, %q) error = %v", keyID, err)
		}
		if _, err := RestoreProof(validUUID, math.MaxInt64, keyID); err != nil {
			t.Errorf("RestoreProof(valid UUID, max generation, %q) error = %v", keyID, err)
		}
	}
}
