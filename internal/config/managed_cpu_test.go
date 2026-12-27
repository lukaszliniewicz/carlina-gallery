package config

import "testing"

func TestManagedCPUCredentialReferenceIsOptionalAndAbsolute(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		path  string
		valid bool
	}{
		{"", true},
		{"/etc/carlina-gallery/openclip-api.key", true},
		{"relative.key", false},
		{"/", false},
	} {
		cfg, err := LoadWithLookup(mapLookup(map[string]string{"CARLINA_MANAGED_CPU_KEY_FILE": test.path}))
		if (err == nil) != test.valid {
			t.Fatalf("managed credential reference validity differs: %v", err)
		}
		if test.valid && cfg.ManagedCPUKeyFile != test.path {
			t.Fatal("managed credential reference was not retained")
		}
	}
}
