package nextcloud

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/safedial"
)

func TestServersFollowTheSetting(t *testing.T) {
	t.Parallel()
	setting := &fakeSetting{}
	servers, err := NewServers(setting, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := servers.Connect(t.Context()); !errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
		t.Fatalf("Connect() without an address = %v", err)
	}

	setting.save(nextcloudsettings.Server{URL: "https://old.example.com"})
	first, err := servers.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if again, err := servers.Connect(t.Context()); err != nil || again.Client != first.Client {
		t.Fatalf("Connect() made another client for the same server, %v", err)
	}
	setting.save(nextcloudsettings.Server{URL: "https://old.example.com", OwnNetwork: true})
	if changed, err := servers.Connect(t.Context()); err != nil || changed.Client == first.Client {
		t.Fatalf("Connect() used the client of the public server for one in the own network, %v", err)
	}
	if account, err := servers.ConnectAccount(t.Context(), "https://old.example.com"); err != nil || account.URL() != "https://old.example.com" {
		t.Fatalf("ConnectAccount() = %+v, %v", account, err)
	}

	setting.save(nextcloudsettings.Server{URL: "https://new.example.com"})
	if _, err := servers.ConnectAccount(t.Context(), "https://old.example.com"); !errors.Is(err, nextcloudsettings.ErrChanged) {
		t.Fatalf("ConnectAccount() for the old server = %v", err)
	}
	setting.err = errors.New("no database")
	if _, err := servers.Connect(t.Context()); !errors.Is(err, setting.err) {
		t.Fatalf("Connect() without a setting = %v", err)
	}
}

func TestConnectionStopsWhenTheSettingChanges(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		now  nextcloudsettings.Server
		want error
	}{
		{"another address", nextcloudsettings.Server{URL: "https://new.example.com"}, nextcloudsettings.ErrChanged},
		{"another network", nextcloudsettings.Server{URL: "https://cloud.example.com", OwnNetwork: true}, nextcloudsettings.ErrChanged},
		{"switched off", nextcloudsettings.Server{}, nextcloudsettings.ErrSwitchedOff},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			remote := newFakeNextcloud(t, "cloud.example.com")
			setting := &fakeSetting{server: nextcloudsettings.Server{URL: "https://cloud.example.com"}}
			servers := serversFor(t, setting, remote)
			connection, err := servers.Connect(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			request := func() error {
				return connection.Client.DeleteAppPassword(t.Context(), "person", []byte("app-password-0123456789"))
			}
			if err := request(); err != nil {
				t.Fatalf("request before the change: %v", err)
			}
			setting.save(test.now)
			if err := request(); !errors.Is(err, test.want) {
				t.Fatalf("request after the change = %v, want %v", err, test.want)
			}
			// A pool may open a connection for a request that has already started.
			transport := connection.Client.httpClient.Transport.(preflightRoundTripper)
			if _, err := transport.DialContext(t.Context(), "tcp", "cloud.example.com:443"); !errors.Is(err, test.want) {
				t.Fatalf("network connection after the change = %v, want %v", err, test.want)
			}
			if got := remote.passwords.Load(); got != 1 {
				t.Fatalf("%d requests with a password reached the server, want 1", got)
			}
		})
	}
}

func TestServersCloseTheConnectionsOfTheOldServer(t *testing.T) {
	t.Parallel()
	remote := newFakeNextcloud(t, "cloud.example.com")
	setting := &fakeSetting{server: nextcloudsettings.Server{URL: "https://cloud.example.com"}}
	servers := serversFor(t, setting, remote)
	connection, err := servers.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Client.Version(t.Context()); err != nil {
		t.Fatal(err)
	}
	setting.save(nextcloudsettings.Server{URL: "https://new.example.com"})
	if _, err := servers.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-remote.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection to the old server stays open")
	}
}

func TestDeletePasswordReachesTheServerThatIssuedIt(t *testing.T) {
	t.Parallel()
	before, now := newFakeNextcloud(t, "old.example.com"), newFakeNextcloud(t, "cloud.example.com")
	setting := &fakeSetting{server: nextcloudsettings.Server{URL: "https://cloud.example.com"}}
	servers := serversFor(t, setting, before, now)
	password := []byte("app-password-0123456789")
	for _, server := range []nextcloudsettings.Server{{URL: "https://old.example.com"}, {URL: "https://cloud.example.com"}} {
		if err := servers.DeletePassword(t.Context(), server, "person", password); err != nil {
			t.Fatal(err)
		}
	}
	if before.passwords.Load() != 1 || now.passwords.Load() != 1 {
		t.Fatalf("requests = %d to the old server and %d to the saved one, want one each", before.passwords.Load(), now.passwords.Load())
	}
	setting.save(nextcloudsettings.Server{})
	if err := servers.DeletePassword(t.Context(), nextcloudsettings.Server{URL: "https://old.example.com"}, "person", password); !errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
		t.Fatalf("DeletePassword() while Nextcloud is off = %v", err)
	}
}

func TestTestAServer(t *testing.T) {
	t.Parallel()
	const fine = `{"installed":true,"maintenance":false,"version":"31.0.2.1","versionstring":"31.0.2","productname":"Nextcloud"}`
	for _, test := range []struct {
		name       string
		status     int
		body       string
		address    string
		ownNetwork bool
		untrusted  bool
		want       error
	}{
		{name: "Nextcloud", body: fine},
		{name: "Nextcloud in the own network", body: fine, address: "192.168.1.20", ownNetwork: true},
		{name: "private address", body: fine, address: "192.168.1.20", want: safedial.ErrRefused},
		{name: "public address", body: fine, ownNetwork: true, want: safedial.ErrRefused},
		{name: "certificate of nobody", body: fine, untrusted: true, want: ErrCertificate},
		{name: "maintenance", body: strings.Replace(fine, `"maintenance":false`, `"maintenance":true`, 1), want: ErrMaintenance},
		{name: "not installed", body: strings.Replace(fine, `"installed":true`, `"installed":false`, 1), want: ErrNotNextcloud},
		{name: "another program", body: `<html></html>`, want: ErrNotNextcloud},
		{name: "no such page", status: http.StatusNotFound, body: `{}`, want: ErrNotNextcloud},
		{name: "server error", status: http.StatusBadGateway, body: fine, want: errAnyOther},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			remote := newFakeNextcloud(t, "cloud.example.com")
			remote.status, remote.statusBody = test.status, test.body
			servers := serversFor(t, &fakeSetting{}, remote)
			if test.address != "" {
				servers.options.Resolver = &recordingResolver{addresses: []netip.Addr{netip.MustParseAddr(test.address)}}
			}
			if test.untrusted {
				servers.options.RootCAs = x509.NewCertPool()
			}
			version, err := servers.Test(t.Context(), nextcloudsettings.Server{URL: "https://cloud.example.com", OwnNetwork: test.ownNetwork})
			switch {
			case test.want == nil && (err != nil || version != "31.0.2"):
				t.Fatalf("Test() = %q, %v", version, err)
			case test.want == errAnyOther && (err == nil || errors.Is(err, ErrNotNextcloud) || errors.Is(err, ErrMaintenance) || errors.Is(err, ErrCertificate)):
				t.Fatalf("Test() = %q, %v, want another error", version, err)
			case test.want != nil && test.want != errAnyOther && !errors.Is(err, test.want):
				t.Fatalf("Test() = %q, %v, want %v", version, err, test.want)
			}
			if remote.passwords.Load() != 0 {
				t.Fatal("the test sent a password")
			}
		})
	}
	servers := serversFor(t, &fakeSetting{})
	servers.options.Dialer = &net.Dialer{}
	servers.options.Resolver = &recordingResolver{}
	if _, err := servers.Test(t.Context(), nextcloudsettings.Server{URL: "https://nowhere.example.com"}); !errors.Is(err, safedial.ErrUnresolved) {
		t.Fatalf("Test() of a name that does not exist = %v", err)
	}
	if _, err := servers.Test(t.Context(), nextcloudsettings.Server{URL: "http://cloud.example.com"}); !errors.Is(err, nextcloudsettings.ErrInvalidAddress) {
		t.Fatalf("Test() without HTTPS = %v", err)
	}
}

var errAnyOther = errors.New("any other error")

type fakeSetting struct {
	mu     sync.Mutex
	server nextcloudsettings.Server
	err    error
}

func (setting *fakeSetting) Server(context.Context) (nextcloudsettings.Server, error) {
	setting.mu.Lock()
	defer setting.mu.Unlock()
	return setting.server, setting.err
}

func (setting *fakeSetting) save(server nextcloudsettings.Server) {
	setting.mu.Lock()
	defer setting.mu.Unlock()
	setting.server = server
}

// fakeNextcloud is a Nextcloud with a certificate for *.example.com. It counts
// the requests that carry a password.
type fakeNextcloud struct {
	*httptest.Server
	host       string
	status     int
	statusBody string
	passwords  atomic.Int32
	closed     chan struct{}

	issued        atomic.Int32
	keepPasswords atomic.Bool  // refuses to delete an app password
	beforeAnswer  func(string) // sees the path of each request
}

func newFakeNextcloud(t *testing.T, host string) *fakeNextcloud {
	t.Helper()
	remote := &fakeNextcloud{host: host, closed: make(chan struct{}, 16),
		statusBody: `{"installed":true,"maintenance":false,"versionstring":"31.0.2"}`}
	remote.Server = httptest.NewUnstartedServer(http.HandlerFunc(remote.serve))
	remote.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case remote.closed <- struct{}{}:
			default:
			}
		}
	}
	remote.Config.ErrorLog = log.New(io.Discard, "", 0)
	remote.StartTLS()
	t.Cleanup(remote.Close)
	return remote
}

func (remote *fakeNextcloud) serve(writer http.ResponseWriter, request *http.Request) {
	if _, _, found := request.BasicAuth(); found {
		remote.passwords.Add(1)
	}
	if remote.beforeAnswer != nil {
		remote.beforeAnswer(request.URL.Path)
	}
	ocs := func(data any) {
		_ = json.NewEncoder(writer).Encode(map[string]any{"ocs": map[string]any{
			"meta": map[string]any{"status": "ok", "statuscode": 200}, "data": data,
		}})
	}
	address := "https://" + remote.host
	writer.Header().Set("Content-Type", "application/json")
	switch request.URL.Path {
	case "/index.php/login/v2":
		_ = json.NewEncoder(writer).Encode(map[string]any{"login": address + "/login/v2/flow",
			"poll": map[string]any{"token": strings.Repeat("t", 64), "endpoint": address + "/login/v2/poll"}})
	case "/login/v2/poll":
		_ = json.NewEncoder(writer).Encode(map[string]any{"server": address, "loginName": "person",
			"appPassword": fmt.Sprintf("app-password-%d-of-%s", remote.issued.Add(1), remote.host)})
	case "/ocs/v2.php/cloud/user":
		ocs(map[string]any{"id": "person", "display-name": "Person"})
	case "/remote.php/dav/files/person":
		writer.WriteHeader(http.StatusMultiStatus)
	case "/ocs/v2.php/cloud/capabilities":
		ocs(map[string]any{"version": map[string]any{"major": 31}, "capabilities": map[string]any{}})
	case "/status.php":
		if remote.status != 0 {
			writer.WriteHeader(remote.status)
		}
		_, _ = writer.Write([]byte(remote.statusBody))
	case "/ocs/v2.php/core/apppassword":
		if remote.keepPasswords.Load() {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		ocs([]any{})
	default:
		writer.WriteHeader(http.StatusNotFound)
	}
}

// serversFor connects to fake servers by name. Every name has a public address
// that leads to the fake server.
func serversFor(t *testing.T, setting SavedServer, remotes ...*fakeNextcloud) *Servers {
	t.Helper()
	servers, err := NewServers(setting, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	roots, network := x509.NewCertPool(), fakeNetwork{}
	for index, remote := range remotes {
		roots.AddCert(remote.Certificate())
		address := netip.AddrFrom4([4]byte{93, 184, 216, byte(34 + index)})
		network[remote.host], network[address.String()] = address.String(), remote.Listener.Addr().String()
	}
	servers.options = boundClientOptions{Resolver: network, Dialer: network, RootCAs: roots}
	return servers
}

type fakeNetwork map[string]string

func (network fakeNetwork) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	address, err := netip.ParseAddr(network[host])
	return []netip.Addr{address}, err
}

func (network fakeNetwork) DialContext(ctx context.Context, _, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	target := network[host]
	if target == "" { // An address of a single test, which has one server.
		for _, value := range network {
			if _, _, err := net.SplitHostPort(value); err == nil {
				target = value
			}
		}
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", target)
}
