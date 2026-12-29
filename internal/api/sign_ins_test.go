package api

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func TestManyWrongPasswordsFromOneAddress(t *testing.T) {
	t.Parallel()
	now := authTestNow
	service := authenticatedStub(identity.SystemRoleUser)
	handler := New(Dependencies{Identity: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return now }})
	signIn := func(from string, answer error) *httptest.ResponseRecorder {
		service.loginErr = answer
		request := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"a long test password"}`))
		request.Header.Set("Content-Type", "application/json")
		request.RemoteAddr = "172.18.0.1:4000"
		request.Header.Set("X-Forwarded-For", from)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	const visitor, other = "203.0.113.7", "203.0.113.8"
	expect := func(what string, response *httptest.ResponseRecorder, status int) {
		t.Helper()
		if response.Code != status {
			t.Fatalf("%s: status %d, want %d: %s", what, response.Code, status, response.Body)
		}
	}
	// Neither a right password nor a fault of the gallery counts.
	for range 2 * wrongSignIns {
		expect("a right password", signIn(visitor, nil), http.StatusOK)
		expect("a fault", signIn(visitor, errors.New("no database")), http.StatusInternalServerError)
	}
	for range wrongSignIns {
		expect("a wrong password", signIn(visitor, identity.ErrInvalidCredentials), http.StatusUnauthorized)
	}
	calls := service.loginCalls
	refused := signIn(visitor, nil)
	expect("one too many", refused, http.StatusTooManyRequests)
	if refused.Header().Get("Retry-After") != "10" || service.loginCalls != calls || !strings.Contains(refused.Body.String(), `"too_many_sign_ins"`) {
		t.Errorf("one too many: %v, %d passwords checked, %s", refused.Header(), service.loginCalls-calls, refused.Body)
	}
	expect("somebody else", signIn(other, nil), http.StatusOK)
	now = now.Add(signInReturns)
	expect("after a while", signIn(visitor, identity.ErrInvalidCredentials), http.StatusUnauthorized)
	expect("at once again", signIn(visitor, nil), http.StatusTooManyRequests)
	now = now.Add(time.Hour)
	for range wrongSignIns {
		expect("after an hour", signIn(visitor, identity.ErrInvalidCredentials), http.StatusUnauthorized)
	}
}

func TestManyAddressesNeedLittleMemory(t *testing.T) {
	t.Parallel()
	now := authTestNow
	attempts := newSignIns(func() time.Time { return now })
	for number := range 3 * signInAddresses {
		address := netip.MustParsePrefix(fmt.Sprintf("2001:db8:%x:%x::/64", number>>16, number&0xffff))
		if wait := attempts.try(address); wait != 0 {
			t.Fatalf("address %d has to wait %s", number, wait)
		}
		if len(attempts.full) > signInAddresses {
			t.Fatalf("%d addresses are known", len(attempts.full))
		}
	}
	now = now.Add(time.Hour)
	attempts.forget(now)
	if len(attempts.full) != 0 {
		t.Errorf("%d addresses are still known after an hour", len(attempts.full))
	}
}

func TestWhereASignInComesFrom(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ peer, forwarded, want string }{
		{"203.0.113.7:4000", "", "203.0.113.7/32"},
		{"203.0.113.7:4000", "198.51.100.1", "203.0.113.7/32"}, // no proxy, so nobody has checked this
		{"127.0.0.1:4000", "198.51.100.1", "198.51.100.1/32"},
		{"172.18.0.1:4000", "1.1.1.1, 198.51.100.1", "198.51.100.1/32"},
		{"172.18.0.1:4000", "1.1.1.1, 198.51.100.1, 192.168.1.2", "198.51.100.1/32"}, // two proxies
		{"172.18.0.1:4000", "192.168.1.20", "192.168.1.20/32"},
		{"172.18.0.1:4000", "", "172.18.0.1/32"},
		{"172.18.0.1:4000", "unknown", "172.18.0.1/32"},
		{"[2001:db8:1:2:3:4:5:6]:4000", "", "2001:db8:1:2::/64"},
		{"[::1]:4000", "2001:db8:1:2::9", "2001:db8:1:2::/64"},
		{"[::ffff:172.18.0.1]:4000", "::ffff:198.51.100.1", "198.51.100.1/32"},
		{"[fe80::1%eth0]:4000", "", "fe80::/64"},
	} {
		request := httptest.NewRequest(http.MethodPost, "/", nil)
		request.RemoteAddr = test.peer
		if test.forwarded != "" {
			request.Header.Set("X-Forwarded-For", test.forwarded)
		}
		if got := signInFrom(request).String(); got != test.want {
			t.Errorf("%s with %q is %s, want %s", test.peer, test.forwarded, got, test.want)
		}
	}
}
