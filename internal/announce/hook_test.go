package announce

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/safedial"
)

func TestSignatureCoversTimeAndBody(t *testing.T) {
	secret := []byte("0123456789abcdef")
	when := time.Unix(1767225600, 0)
	header := sign(secret, when, []byte(`{"changes":[]}`))
	moment, given, found := strings.Cut(header, ",")
	if !found || moment != "t=1767225600" || !strings.HasPrefix(given, "v1=") {
		t.Fatalf("header = %q", header)
	}
	signature := hmac.New(sha256.New, secret)
	signature.Write([]byte(`1767225600.{"changes":[]}`))
	if want := "v1=" + hex.EncodeToString(signature.Sum(nil)); given != want {
		t.Fatalf("signature = %q, want %q", given, want)
	}
	if same := sign(secret, when, []byte(`{"changes":[{"folder":"Photos"}]}`)); same == header {
		t.Fatal("another body has the same signature")
	}
	if later := sign(secret, when.Add(time.Second), []byte(`{"changes":[]}`)); later == header {
		t.Fatal("another time has the same signature")
	}
}

func TestCheckAddress(t *testing.T) {
	for _, valid := range []string{"", "http://127.0.0.1:8080/hook", "https://hooks.example.com/carlina?token=1"} {
		if err := checkAddress(valid); err != nil {
			t.Errorf("%q: %v", valid, err)
		}
	}
	for _, invalid := range []string{"ftp://example.com", "https://user:pass@example.com", "https://example.com/#fragment", "https://example.com/" + strings.Repeat("a", 500), "https://", "not an address"} {
		if err := checkAddress(invalid); !errors.Is(err, ErrInvalidAddress) {
			t.Errorf("%q: %v, want ErrInvalidAddress", invalid, err)
		}
	}
}

func TestHookClientDoesNotFollowRedirects(t *testing.T) {
	var reached atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		reached.Store(true)
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, target.URL, http.StatusFound)
	}))
	defer redirect.Close()
	response, err := hookClient(false).Get(redirect.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusFound || reached.Load() {
		t.Fatalf("status = %d, target reached = %t", response.StatusCode, reached.Load())
	}
}

func TestHookClientNeverUsesAProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
	t.Setenv("http_proxy", "http://127.0.0.1:9")
	t.Setenv("NO_PROXY", "")
	resolver := &fakeHookResolver{addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}
	dialer := &fakeHookDialer{}
	client := newHookClient(false, resolver, dialer)
	request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://photos.example.test:8123/hook", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = client.Do(request)
	if len(dialer.dialled) == 0 || dialer.dialled[0] != "127.0.0.1:8123" {
		t.Fatalf("dialled %v, want the target and not the proxy", dialer.dialled)
	}
}

func TestHookReachesHTTPOnlyOnThisComputerOrInTheOwnNetwork(t *testing.T) {
	refused := func(t *testing.T, encrypted bool, addresses ...string) {
		t.Helper()
		parsed := make([]netip.Addr, len(addresses))
		for index, address := range addresses {
			parsed[index] = netip.MustParseAddr(address)
		}
		dialer := &fakeHookDialer{}
		client := newHookClient(encrypted, &fakeHookResolver{addresses: parsed}, dialer)
		scheme := "http"
		if encrypted {
			scheme = "https"
		}
		request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, scheme+"://place.example.test/hook", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.Do(request)
		if !errors.Is(err, safedial.ErrRefused) || len(dialer.dialled) != 0 {
			t.Fatalf("%s %v: error = %v, dialled %v, want refused", scheme, addresses, err, dialer.dialled)
		}
	}
	refused(t, false, "93.184.216.34")
	refused(t, false, "93.184.216.34", "192.168.1.20")

	dialled := func(t *testing.T, encrypted bool, address, want string) {
		t.Helper()
		dialer := &fakeHookDialer{}
		client := newHookClient(encrypted, &fakeHookResolver{addresses: []netip.Addr{netip.MustParseAddr(address)}}, dialer)
		scheme := "http"
		if encrypted {
			scheme = "https"
		}
		request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, scheme+"://place.example.test/hook", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = client.Do(request)
		if len(dialer.dialled) != 1 || dialer.dialled[0] != want {
			t.Fatalf("%s %s: dialled %v, want %s", scheme, address, dialer.dialled, want)
		}
	}
	dialled(t, false, "127.0.0.1", "127.0.0.1:80")
	dialled(t, false, "192.168.1.20", "192.168.1.20:80")
	dialled(t, false, "100.64.0.8", "100.64.0.8:80")
	dialled(t, true, "93.184.216.34", "93.184.216.34:443")
}

func TestProblemHidesAddressesAndNames(t *testing.T) {
	problem := &Problem{Reason: Refused, Cause: &url.Error{Op: "Post", URL: "https://cloud.example.com/secret/folder", Err: errors.New("connection refused")}}
	if text := problem.Error(); strings.Contains(text, "cloud.example.com") || strings.Contains(text, "secret") {
		t.Fatalf("Error() = %q", text)
	}
}

type fakeHookResolver struct {
	addresses []netip.Addr
}

func (resolver *fakeHookResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return resolver.addresses, nil
}

type fakeHookDialer struct {
	dialled []string
}

func (dialer *fakeHookDialer) DialContext(_ context.Context, _, address string) (net.Conn, error) {
	dialer.dialled = append(dialer.dialled, address)
	left, right := net.Pipe()
	_ = right.Close()
	return left, nil
}
