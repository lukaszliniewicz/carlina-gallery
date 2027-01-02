package providers

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

func TestWhereAModelWorks(t *testing.T) {
	names := map[string][]string{
		"home.example.org": {"192.168.1.20"}, "vpn.example.org": {"100.101.102.103", "fd7a:115c:a1e0::1"}, "api.example.org": {"203.0.113.9"},
		"both.example.org": {"192.168.1.20", "203.0.113.9"}, "mapped.example.org": {"::ffff:10.0.0.4"}, "empty.example.org": {},
	}
	lookup := func(_ context.Context, _, host string) ([]netip.Addr, error) {
		known, exists := names[host]
		if !exists {
			return nil, errors.New("no such host")
		}
		var addresses []netip.Addr
		for _, address := range known {
			addresses = append(addresses, netip.MustParseAddr(address))
		}
		return addresses, nil
	}
	for _, test := range []struct {
		kind     search.ProviderKind
		endpoint string
		want     Place
	}{
		{search.ProviderOwn, "", PlaceHere},
		{search.ProviderVertex, "", PlaceOutside},
		{search.ProviderLlamaCPP, "http://localhost:8080", PlaceHere},
		{search.ProviderLlamaCPP, "http://127.0.0.1:8080", PlaceHere},
		{search.ProviderLlamaCPP, "https://[::1]:8080", PlaceHere},
		{search.ProviderSecondLook, "http://host.docker.internal:8090/v1", PlaceHere},
		{search.ProviderLlamaCPP, "http://192.168.1.20:8080", PlaceNetwork},
		{search.ProviderLlamaCPP, "https://100.101.102.103", PlaceNetwork},
		{search.ProviderLlamaCPP, "http://llama:8080", PlaceNetwork},
		{search.ProviderLlamaCPP, "https://home.example.org", PlaceNetwork},
		{search.ProviderLlamaCPP, "https://vpn.example.org", PlaceNetwork},
		{search.ProviderLlamaCPP, "https://mapped.example.org", PlaceNetwork},
		{search.ProviderOpenAIMultimodal, "https://203.0.113.9", PlaceOutside},
		{search.ProviderOpenAIMultimodal, "https://api.example.org", PlaceOutside},
		{search.ProviderOpenAIMultimodal, "https://both.example.org", PlaceOutside},
		{search.ProviderOpenAIMultimodal, "https://empty.example.org", PlaceOutside},
		{search.ProviderOpenAIMultimodal, "https://unknown.example.org", PlaceOutside},
	} {
		if got := (ProviderConfig{Kind: test.kind, Endpoint: test.endpoint}).place(t.Context(), lookup); got != test.want {
			t.Errorf("%s %q is %q, want %q", test.kind, test.endpoint, got, test.want)
		}
	}
}
