package mapsettings

import (
	"strings"
	"testing"
)

func TestMapValidatesTheStyleAddressAndNamesItsServer(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		style  string
		valid  bool
		origin string
	}{
		{"", true, ""},
		{"/maps/style.json", true, ""},
		{"https://tiles.openfreemap.org/styles/liberty", true, "https://tiles.openfreemap.org"},
		{"https://maps.example.org:8443/style.json?key=abc", true, "https://maps.example.org:8443"},
		{"http://192.168.1.20:8080/style.json", true, "http://192.168.1.20:8080"},
		{"https://maps.example.org:65535/style.json", true, "https://maps.example.org:65535"},
		{"https://maps.example.org:65536/style.json", false, ""},
		{"https://maps.example.org:0/style.json", false, ""},
		{"//maps.example.org/style.json", false, ""},
		{"maps.example.org/style.json", false, ""},
		{"javascript:alert(1)", false, ""},
		{"ftp://maps.example.org/style.json", false, ""},
		{"https:///style.json", false, ""},
		{"https://person:secret@maps.example.org/style.json", false, ""},
		{"https://maps.example.org/style.json#part", false, ""},
		{"https://maps.example.org;script-src/style.json", false, ""},
		{"https://maps.example.org,evil.example/style.json", false, ""},
		{"https://*/style.json", false, ""},
		{"https://maps.example.org/a b", false, ""},
		{"https://maps.example.org/" + strings.Repeat("a", maxStyleURLLength), false, ""},
	} {
		chosen := Map{StyleURL: test.style}
		if err := chosen.Validate(); (err == nil) != test.valid {
			t.Errorf("Validate(%.60q) = %v, want valid %t", test.style, err, test.valid)
		}
		if origin := chosen.Origin(); origin != test.origin {
			t.Errorf("Origin(%.60q) = %q, want %q", test.style, origin, test.origin)
		}
	}
}
