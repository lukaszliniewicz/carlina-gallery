// Package safedial connects to servers whose address a person has entered. It
// checks every address that a name resolves to and dials the address it has
// checked, so a name cannot point somewhere else between the check and the
// connection. Its errors never contain an address.
package safedial

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"time"
)

var (
	// ErrRefused means that the name resolves to an address, or is one, that
	// the caller does not allow. Nothing was dialled.
	ErrRefused = errors.New("the address of the server is not allowed")

	ErrMalformed  = errors.New("malformed server address")
	ErrUnresolved = errors.New("the name of the server could not be resolved")
	ErrDialFailed = errors.New("the server could not be reached")
)

// Resolver is the part of net.Resolver that a Dialer needs. It has to return
// the complete answer, because one refused address refuses all of them.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// ContextDialer is the part of net.Dialer that a Dialer needs. It is only ever
// given an IP address and a port, never a name.
type ContextDialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

// Dialer opens connections to the addresses that Allowed accepts. Its
// DialContext fits http.Transport, which calls it for every new connection.
type Dialer struct {
	// Allowed is Public, OwnNetwork or a function of the caller. It never sees
	// an IPv4 address in its IPv6 form or an address with a zone.
	Allowed func(netip.Addr) bool

	Resolver Resolver      // net.DefaultResolver when nil
	Dialer   ContextDialer // a net.Dialer with a limit of ten seconds when nil
}

func (dialer Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil || host == "" || !validPort(port) {
		return nil, ErrMalformed
	}
	addresses, err := dialer.resolve(ctx, network, host)
	if err != nil {
		return nil, err
	}
	// The whole answer is checked before anything is dialled. Otherwise the
	// order of the answer would decide whether a mixed one is accepted.
	usable := make([]netip.Addr, 0, len(addresses))
	for _, candidate := range addresses {
		candidate = candidate.Unmap()
		if !candidate.IsValid() || candidate.Zone() != "" || dialer.Allowed == nil || !dialer.Allowed(candidate) {
			return nil, ErrRefused
		}
		if matchesNetwork(candidate, network) {
			usable = append(usable, candidate)
		}
	}
	if len(usable) == 0 {
		return nil, ErrUnresolved
	}
	next := dialer.Dialer
	if next == nil {
		next = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	}
	for _, candidate := range usable {
		connection, err := next.DialContext(ctx, network, net.JoinHostPort(candidate.String(), port))
		if err == nil && connection != nil {
			return connection, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
	}
	return nil, ErrDialFailed
}

func (dialer Dialer) resolve(ctx context.Context, network, host string) ([]netip.Addr, error) {
	if literal, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{literal}, nil
	}
	resolver := dialer.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	family := "ip"
	switch network {
	case "tcp4":
		family = "ip4"
	case "tcp6":
		family = "ip6"
	}
	addresses, err := resolver.LookupNetIP(ctx, family, host)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil || len(addresses) == 0 {
		return nil, ErrUnresolved
	}
	return addresses, nil
}

func matchesNetwork(address netip.Addr, network string) bool {
	switch network {
	case "tcp4":
		return address.Is4()
	case "tcp6":
		return address.Is6()
	default:
		return true
	}
}

func validPort(raw string) bool {
	port, err := strconv.ParseUint(raw, 10, 16)
	return err == nil && port > 0
}

// OwnNetwork accepts the private addresses of a home or office network and of
// a VPN such as Tailscale. It refuses the machine itself.
func OwnNetwork(address netip.Addr) bool {
	return contains(ownNetworkPrefixes[:], address)
}

// Public accepts only addresses that the whole internet can reach.
func Public(address netip.Addr) bool {
	if !address.IsGlobalUnicast() || address.Is6() && !globalIPv6Prefix.Contains(address) {
		return false
	}
	return !contains(specialPrefixes[:], address)
}

func contains(prefixes []netip.Prefix, address netip.Addr) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

var ownNetworkPrefixes = [...]netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("fc00::/7"),
}

var globalIPv6Prefix = netip.MustParsePrefix("2000::/3")

// netip.Addr.IsGlobalUnicast accepts private addresses and most of the ranges
// that are reserved for a special use, so Public needs this list.
var specialPrefixes = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.31.196.0/24"),
	netip.MustParsePrefix("192.52.193.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("192.175.48.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:1::/32"),
	netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("2001:3::/32"),
	netip.MustParsePrefix("2001:4:112::/48"),
	netip.MustParsePrefix("2001:10::/28"),
	netip.MustParsePrefix("2001:20::/28"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("ff00::/8"),
}
