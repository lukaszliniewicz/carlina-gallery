package providers

import (
	"context"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/safedial"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

// Place is where a model works. Everybody whose photos or words it gets may know that,
// but not its address.
type Place string

const (
	// PlaceHere is the computer of the gallery.
	PlaceHere Place = "here"
	// PlaceNetwork is a home or office network or a VPN. A container beside the gallery
	// counts as well, because its name does not say on which computer it is.
	PlaceNetwork Place = "network"
	PlaceOutside Place = "outside"
)

// lookupTime is how long somebody waits to learn where a name leads.
const lookupTime = time.Second

// place says where a provider is. If that is not certain, it is outside, because nobody
// should think that photos stay in the house when they may not.
func (provider ProviderConfig) place(ctx context.Context, lookup func(ctx context.Context, network, host string) ([]netip.Addr, error)) Place {
	if provider.Kind == search.ProviderOwn {
		return PlaceHere
	}
	endpoint, err := url.Parse(provider.Endpoint)
	if err != nil || endpoint.Hostname() == "" {
		return PlaceOutside
	}
	host := strings.ToLower(strings.TrimSuffix(endpoint.Hostname(), "."))
	if host == "localhost" || host == "host.docker.internal" {
		return PlaceHere
	}
	if address, err := netip.ParseAddr(host); err == nil {
		return placeOf(address)
	}
	if endpoint.Scheme == "http" {
		return PlaceNetwork // The client refuses to go further without encryption.
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTime)
	defer cancel()
	addresses, err := lookup(ctx, "ip", host)
	if err != nil || len(addresses) == 0 {
		return PlaceOutside
	}
	for _, address := range addresses {
		if placeOf(address) == PlaceOutside {
			return PlaceOutside
		}
	}
	return PlaceNetwork
}

func placeOf(address netip.Addr) Place {
	switch address = address.Unmap(); {
	case address.IsLoopback():
		return PlaceHere
	case safedial.OwnNetwork(address):
		return PlaceNetwork
	default:
		return PlaceOutside
	}
}
