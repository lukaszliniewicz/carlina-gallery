package identity

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalizeInitialLibraryName(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		input   string
		want    string
		wantErr error
	}{
		{name: "trimmed", input: "  Photos  ", want: "Photos"},
		{name: "unicode", input: "Zdjęcia rodzinne", want: "Zdjęcia rodzinne"},
		{name: "empty", input: " \t ", wantErr: ErrInvalidInput},
		{name: "too long", input: strings.Repeat("a", 201), wantErr: ErrInvalidInput},
		{name: "invalid utf8", input: string([]byte{0xff}), wantErr: ErrInvalidInput},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			got, err := normalizeInitialLibraryName(test.input)
			if !errors.Is(err, test.wantErr) || got != test.want {
				t.Fatalf("normalizeInitialLibraryName(%q) = %q, %v; want %q, %v", test.input, got, err, test.want, test.wantErr)
			}
		})
	}
}

func TestInitialLibraryStoreConfigurationValidation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		key  string
		want bool
	}{
		{name: "managed originals", key: "managed-originals", want: true},
		{name: "derivatives with punctuation", key: "thumbs.v1", want: true},
		{name: "empty", key: "", want: false},
		{name: "uppercase", key: "Photos", want: false},
		{name: "digit prefix", key: "1photos", want: false},
		{name: "path", key: "stores/photos", want: false},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			if got := onboardingStoreKeyValid(test.key); got != test.want {
				t.Fatalf("onboardingStoreKeyValid(%q) = %t, want %t", test.key, got, test.want)
			}
		})
	}
	if (&Repository{managedOriginalStoreKey: "managed-originals", derivativeStoreKey: "derivatives"}).initialLibraryStoresConfigured() != true {
		t.Fatal("valid configured stores reported unavailable")
	}
	if (&Repository{managedOriginalStoreKey: "managed-originals"}).initialLibraryStoresConfigured() != false {
		t.Fatal("missing derivative store reported configured")
	}
	if (&Repository{managedOriginalStoreKey: "local", derivativeStoreKey: "local"}).initialLibraryStoresConfigured() != false {
		t.Fatal("identical stores reported configured")
	}
}
