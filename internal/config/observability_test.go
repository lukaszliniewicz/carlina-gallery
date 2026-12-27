package config

import "testing"

func TestObservabilityIsExplicitAndUsesLiteralAddresses(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, address, profiling string
		valid                    bool
	}{
		{"disabled", "", "", true},
		{"loopback", "127.0.0.1:9400", "true", true},
		{"ipv6", "[::1]:9400", "false", true},
		{"explicit_container_bind", "0.0.0.0:9400", "false", true},
		{"hostname", "example.invalid:9400", "false", false},
		{"other_interface", "192.0.2.1:9400", "false", false},
		{"missing_host", ":9400", "false", false},
		{"ephemeral", "127.0.0.1:0", "false", false},
		{"privileged", "127.0.0.1:80", "false", false},
		{"overflow", "127.0.0.1:65536", "false", false},
		{"profiling_without_listener", "", "true", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := LoadWithLookup(mapLookup(map[string]string{
				"CARLINA_OBSERVABILITY_ADDRESS":   test.address,
				"CARLINA_OBSERVABILITY_PROFILING": test.profiling,
			}))
			if (err == nil) != test.valid {
				t.Fatalf("valid=%v, error=%v", test.valid, err)
			}
			if err == nil && test.address == "" && (cfg.ObservabilityAddress != "" || cfg.ObservabilityProfiling) {
				t.Fatal("default configuration enabled observability")
			}
		})
	}
}
