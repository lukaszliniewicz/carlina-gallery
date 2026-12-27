package credentialpurpose

import "testing"

const validUUID = "018f0c6e-6e55-7c68-91cc-9f50c5f09ba8"

var (
	_ func(string, string) (string, error) = AIProvider
	_ func(string) (string, error)         = NextcloudFlow
	_ func(string) (string, error)         = NextcloudConnector
	_ func(string) (string, error)         = NextcloudCleanup
)

func TestConstructorsReturnExactPurposes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		got  func() (string, error)
		want string
	}{
		{
			name: "AI provider",
			got:  func() (string, error) { return AIProvider("search-service", "https://models.example.com:8443") },
			want: "ai-provider:search-service:https://models.example.com:8443",
		},
		{
			name: "Nextcloud flow",
			got:  func() (string, error) { return NextcloudFlow(validUUID) },
			want: "nextcloud:flow:018f0c6e-6e55-7c68-91cc-9f50c5f09ba8:poll_token",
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

func TestConstructorsRejectInvalidIdentifiers(t *testing.T) {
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
		if _, err := NextcloudFlow(identifier); err == nil {
			t.Errorf("NextcloudFlow(%q) error = nil", identifier)
		}
		if _, err := NextcloudConnector(identifier); err == nil {
			t.Errorf("NextcloudConnector(%q) error = nil", identifier)
		}
		if _, err := NextcloudCleanup(identifier); err == nil {
			t.Errorf("NextcloudCleanup(%q) error = nil", identifier)
		}
	}

	// A colon in the key could make it look like another provider's address.
	for _, key := range []string{"", "Search", "1st", "search:https"} {
		if _, err := AIProvider(key, "https://models.example.com"); err == nil {
			t.Errorf("AIProvider(%q) error = nil", key)
		}
	}
}
