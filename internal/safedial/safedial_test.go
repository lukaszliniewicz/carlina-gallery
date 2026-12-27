package safedial

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func TestDialerResolvesOnceAndDialsTheCheckedAddress(t *testing.T) {
	t.Parallel()
	resolver := &fakeResolver{addresses: addresses("2001:4860:4860::8888")}
	next := &fakeDialer{}
	connection, err := Dialer{Allowed: Public, Resolver: resolver, Dialer: next}.
		DialContext(t.Context(), "tcp", "photos.example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()
	if !slices.Equal(resolver.hosts, []string{"photos.example.com"}) || !slices.Equal(next.dialled, []string{"[2001:4860:4860::8888]:443"}) {
		t.Fatalf("resolved %v, dialled %v", resolver.hosts, next.dialled)
	}
}

func TestDialerRefusesAMixedAnswerBeforeDialling(t *testing.T) {
	t.Parallel()
	next := &fakeDialer{}
	_, err := Dialer{Allowed: Public, Resolver: &fakeResolver{addresses: addresses("93.184.216.34", "192.168.1.20")}, Dialer: next}.
		DialContext(t.Context(), "tcp", "photos.example.com:443")
	if !errors.Is(err, ErrRefused) || len(next.dialled) != 0 {
		t.Fatalf("error = %v, dialled %v", err, next.dialled)
	}
}

func TestDialerChecksTheIPv4AddressInsideAnIPv6One(t *testing.T) {
	t.Parallel()
	next := &fakeDialer{}
	resolver := &fakeResolver{addresses: addresses("::ffff:93.184.216.34")}
	connection, err := Dialer{Allowed: Public, Resolver: resolver, Dialer: next}.
		DialContext(t.Context(), "tcp", "photos.example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()
	if !slices.Equal(next.dialled, []string{"93.184.216.34:443"}) {
		t.Fatalf("dialled %v", next.dialled)
	}
	resolver.addresses = addresses("::ffff:192.168.1.20")
	if _, err := (Dialer{Allowed: Public, Resolver: resolver, Dialer: next}).
		DialContext(t.Context(), "tcp", "photos.example.com:443"); !errors.Is(err, ErrRefused) {
		t.Fatalf("private address in IPv6 form: %v", err)
	}
}

func TestDialerTriesEveryAllowedAddress(t *testing.T) {
	t.Parallel()
	for name, first := range map[string]error{
		"refused":   errors.New("connection refused"),
		"timed out": context.DeadlineExceeded, // the limit of one attempt, not of the request
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			next := &fakeDialer{outcomes: []error{first, nil}}
			connection, err := Dialer{Allowed: Public, Resolver: &fakeResolver{addresses: addresses("93.184.216.34", "93.184.216.35")}, Dialer: next}.
				DialContext(t.Context(), "tcp", "photos.example.com:443")
			if err != nil {
				t.Fatal(err)
			}
			_ = connection.Close()
			if !slices.Equal(next.dialled, []string{"93.184.216.34:443", "93.184.216.35:443"}) {
				t.Fatalf("dialled %v", next.dialled)
			}
		})
	}
}

func TestDialerUsesTheRequestedAddressFamily(t *testing.T) {
	t.Parallel()
	next := &fakeDialer{}
	connection, err := Dialer{Allowed: Public, Resolver: &fakeResolver{addresses: addresses("2001:4860:4860::8888", "93.184.216.34")}, Dialer: next}.
		DialContext(t.Context(), "tcp4", "photos.example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()
	if !slices.Equal(next.dialled, []string{"93.184.216.34:443"}) {
		t.Fatalf("dialled %v", next.dialled)
	}
}

func TestDialerErrorsContainNoAddress(t *testing.T) {
	t.Parallel()
	leak := errors.New("lookup 192.168.1.20: secret")
	_, err := Dialer{Allowed: Public, Resolver: &fakeResolver{err: leak}, Dialer: &fakeDialer{}}.
		DialContext(t.Context(), "tcp", "photos.example.com:443")
	if !errors.Is(err, ErrUnresolved) || errors.Is(err, leak) || strings.Contains(err.Error(), "192.168") {
		t.Fatalf("resolver error = %v", err)
	}
	_, err = Dialer{Allowed: Public, Resolver: &fakeResolver{addresses: addresses("93.184.216.34")}, Dialer: &fakeDialer{outcomes: []error{leak}}}.
		DialContext(t.Context(), "tcp", "photos.example.com:443")
	if !errors.Is(err, ErrDialFailed) || errors.Is(err, leak) || strings.Contains(err.Error(), "192.168") {
		t.Fatalf("dial error = %v", err)
	}
}

func TestDialerStopsWithTheRequest(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	resolver, next := &fakeResolver{addresses: addresses("93.184.216.34")}, &fakeDialer{}
	_, err := Dialer{Allowed: Public, Resolver: resolver, Dialer: next}.DialContext(ctx, "tcp", "photos.example.com:443")
	if !errors.Is(err, context.Canceled) || len(resolver.hosts) != 0 || len(next.dialled) != 0 {
		t.Fatalf("error = %v, resolved %v, dialled %v", err, resolver.hosts, next.dialled)
	}
}

func TestDialerRefusesWhatItCannotCheck(t *testing.T) {
	t.Parallel()
	for address, want := range map[string]error{
		"photos.example.com":     ErrMalformed,
		"photos.example.com:0":   ErrMalformed,
		"photos.example.com:tls": ErrMalformed,
		":443":                   ErrMalformed,
		"[fe80::1%eth0]:443":     ErrRefused,
	} {
		next := &fakeDialer{}
		_, err := Dialer{Allowed: func(netip.Addr) bool { return true }, Resolver: &fakeResolver{addresses: addresses("93.184.216.34")}, Dialer: next}.
			DialContext(t.Context(), "tcp", address)
		if !errors.Is(err, want) || len(next.dialled) != 0 {
			t.Errorf("%s: error = %v, dialled %v", address, err, next.dialled)
		}
	}
	// A forgotten rule allows nothing.
	if _, err := (Dialer{Dialer: &fakeDialer{}}).DialContext(t.Context(), "tcp", "93.184.216.34:443"); !errors.Is(err, ErrRefused) {
		t.Fatalf("no rule: %v", err)
	}
}

func TestPublicAndOwnNetworkShareNoAddress(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		address            string
		public, ownNetwork bool
	}{
		{address: "93.184.216.34", public: true},
		{address: "2001:4860:4860::8888", public: true},
		{address: "10.0.0.8", ownNetwork: true},
		{address: "172.18.0.2", ownNetwork: true},
		{address: "192.168.1.8", ownNetwork: true},
		{address: "fd12:3456::8", ownNetwork: true},
		{address: "100.64.0.8", ownNetwork: true},
		{address: "100.127.255.254", ownNetwork: true},
		{address: "100.63.255.255", public: true},
		{address: "100.128.0.1", public: true},
		{address: "127.0.0.1"},
		{address: "::1"},
		{address: "0.0.0.0"},
		{address: "169.254.169.254"},
		{address: "fe80::8"},
		{address: "ff02::1"},
		{address: "192.0.2.1"},
		{address: "2001:db8::8"},
		{address: "64:ff9b::a00:1"},
		{address: "2002:a00:1::"},
		{address: "255.255.255.255"},
	} {
		address := netip.MustParseAddr(test.address)
		if Public(address) != test.public || OwnNetwork(address) != test.ownNetwork {
			t.Errorf("%s: public %t, own network %t", test.address, Public(address), OwnNetwork(address))
		}
	}
}

func addresses(raw ...string) []netip.Addr {
	parsed := make([]netip.Addr, len(raw))
	for index, value := range raw {
		parsed[index] = netip.MustParseAddr(value)
	}
	return parsed
}

type fakeResolver struct {
	addresses []netip.Addr
	err       error
	hosts     []string
}

func (resolver *fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	resolver.hosts = append(resolver.hosts, host)
	return resolver.addresses, resolver.err
}

type fakeDialer struct {
	outcomes []error
	dialled  []string
}

func (dialer *fakeDialer) DialContext(_ context.Context, _, address string) (net.Conn, error) {
	dialer.dialled = append(dialer.dialled, address)
	if len(dialer.outcomes) >= len(dialer.dialled) && dialer.outcomes[len(dialer.dialled)-1] != nil {
		return nil, dialer.outcomes[len(dialer.dialled)-1]
	}
	left, right := net.Pipe()
	_ = right.Close()
	return left, nil
}
