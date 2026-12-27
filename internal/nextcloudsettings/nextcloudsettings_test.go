package nextcloudsettings

import (
	"strings"
	"testing"
)

func TestNormalizeAddress(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, raw, want string }{
		{"plain", "https://cloud.example.com", "https://cloud.example.com"},
		{"capitals, default port and final slash", "HTTPS://Cloud.Example.com:443/", "https://cloud.example.com"},
		{"other letters", "https://B\u00fccher.example", "https://xn--bcher-kva.example"},
		{"other port", "https://cloud.example.com:8443", "https://cloud.example.com:8443"},
		{"IPv4", "https://192.0.2.7", "https://192.0.2.7"},
		{"IPv6", "https://[2001:DB8::1]:8443", "https://[2001:db8::1]:8443"},
		{"name without dots", "https://nas", "https://nas"},
		{"empty", "", ""},
		{"no scheme", "cloud.example.com", ""},
		{"http", "http://cloud.example.com", ""},
		{"path", "https://cloud.example.com/nextcloud", ""},
		{"credentials", "https://person@cloud.example.com", ""},
		{"query", "https://cloud.example.com/?x=1", ""},
		{"empty query", "https://cloud.example.com/?", ""},
		{"fragment", "https://cloud.example.com/#x", ""},
		{"empty fragment", "https://cloud.example.com/#", ""},
		{"no host", "https://", ""},
		{"only a port", "https://:8443", ""},
		{"no port after the colon", "https://cloud.example.com:", ""},
		{"port zero", "https://cloud.example.com:0", ""},
		{"port too large", "https://cloud.example.com:65536", ""},
		{"port with a leading zero", "https://cloud.example.com:08443", ""},
		{"zone", "https://[fe80::1%25eth0]", ""},
		{"final dot", "https://cloud.example.com.", ""},
		{"underscore", "https://my_cloud.example.com", ""},
		{"space", "https://cloud.example.com ", ""},
		{"line break", "https://cloud.example.com\n", ""},
		{"long label", "https://" + strings.Repeat("a", 64) + ".example.com", ""},
		{"too long", "https://" + strings.Repeat("a.", 1100) + "example.com", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := NormalizeAddress(test.raw)
			if got != test.want || (err == nil) != (test.want != "") {
				t.Fatalf("NormalizeAddress(%.80q) = %q, %v, want %q", test.raw, got, err, test.want)
			}
			if err != nil {
				return
			}
			if again, err := NormalizeAddress(got); err != nil || again != got {
				t.Fatalf("NormalizeAddress(%q) = %q, %v, want it unchanged", got, again, err)
			}
		})
	}
}
