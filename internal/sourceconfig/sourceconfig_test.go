package sourceconfig

import (
	"context"
	"errors"
	"testing"
)

func TestReadSupportedRejectsLegacyEnvironmentBeforeDatabaseAccess(t *testing.T) {
	if _, err := ReadSupported(context.Background(), nil, "https://legacy.example.test"); !errors.Is(err, ErrConflict) {
		t.Fatalf("ReadSupported(legacy environment) error = %v", err)
	}
}

func TestValidOriginsIsCanonicalSortedAndBounded(t *testing.T) {
	valid := []string{"https://cloud-a.example.test", "https://cloud-b.example.test:8443"}
	if !validOrigins([]string{}) || !validOrigins(valid) {
		t.Fatal("valid canonical origins were rejected")
	}
	for _, invalid := range [][]string{
		nil,
		{"http://cloud.example.test"},
		{"https://cloud.example.test/nextcloud"},
		{"https://cloud.example.test:443"},
		{"https://cloud-b.example.test", "https://cloud-a.example.test"},
		{"https://cloud.example.test", "https://cloud.example.test"},
	} {
		if validOrigins(invalid) {
			t.Fatalf("invalid origins accepted: %#v", invalid)
		}
	}
}

func TestValidExistingSelectionMustRemainAllowlisted(t *testing.T) {
	origin := "https://cloud.example.test"
	other := "https://other.example.test"
	if !validExistingSelection(0, nil, nil) || !validExistingSelection(3, &origin, []string{origin}) {
		t.Fatal("valid existing selection rejected")
	}
	for _, test := range []struct {
		generation int64
		origin     *string
		allowed    []string
	}{
		{0, &origin, []string{origin}},
		{1, nil, []string{origin}},
		{1, &origin, nil},
		{1, &other, []string{origin}},
	} {
		if validExistingSelection(test.generation, test.origin, test.allowed) {
			t.Fatalf("invalid selection accepted: %#v", test)
		}
	}
}
