package nextcloud

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoginFlowVerificationAndRevocation(t *testing.T) {
	t.Parallel()
	var ready atomic.Bool
	var deleted atomic.Bool
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch {
		case request.Method == http.MethodPost && request.URL.Path == "/nextcloud/index.php/login/v2":
			writeTestJSON(t, writer, map[string]any{
				"poll":  map[string]string{"token": strings.Repeat("p", 128), "endpoint": server.URL + "/nextcloud/login/v2/poll"},
				"login": server.URL + "/nextcloud/login/v2/flow/one",
			})
		case request.Method == http.MethodPost && request.URL.Path == "/nextcloud/login/v2/poll":
			if err := request.ParseForm(); err != nil || request.Form.Get("token") != strings.Repeat("p", 128) {
				t.Errorf("poll form = %v, %v", request.Form, err)
			}
			if !ready.Load() {
				writer.WriteHeader(http.StatusNotFound)
				return
			}
			writeTestJSON(t, writer, map[string]string{
				"server": server.URL + "/nextcloud", "loginName": "login@example.test",
				"appPassword": strings.Repeat("s", 72),
			})
		case request.Method == http.MethodGet && request.URL.Path == "/nextcloud/ocs/v2.php/cloud/user":
			assertTestAuthentication(t, request)
			writeOCSTestJSON(t, writer, map[string]any{
				"id": "canonical.user", "display-name": "Carlina User", "email": "user@example.test",
			})
		case request.Method == "PROPFIND" && request.URL.Path == "/nextcloud/remote.php/dav/files/canonical.user":
			assertTestAuthentication(t, request)
			if request.Header.Get("Depth") != "0" {
				t.Errorf("DAV Depth = %q", request.Header.Get("Depth"))
			}
			writer.Header().Set("Content-Type", "application/xml")
			writer.WriteHeader(http.StatusMultiStatus)
		case request.Method == http.MethodGet && request.URL.Path == "/nextcloud/ocs/v2.php/cloud/capabilities":
			assertTestAuthentication(t, request)
			writeOCSTestJSON(t, writer, map[string]any{
				"version":      map[string]any{"major": 34, "minor": 0, "micro": 1, "string": "34.0.1"},
				"capabilities": map[string]any{"core": map[string]any{"pollinterval": 60}, "files": map[string]any{"undelete": true, "delete_from_trash": false}},
			})
		case request.Method == http.MethodDelete && request.URL.Path == "/nextcloud/ocs/v2.php/core/apppassword":
			assertTestAuthentication(t, request)
			deleted.Store(true)
			writeOCSTestJSON(t, writer, map[string]any{})
		default:
			t.Errorf("unexpected request: %s %s", request.Method, request.URL.String())
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := newLegacyClient(server.URL+"/nextcloud/", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	flow, err := client.StartFlow(ctx)
	if err != nil || flow.LoginURL == "" || len(flow.PollToken) != 128 {
		t.Fatalf("StartFlow() = %+v, %v", flow, err)
	}
	if _, err := client.Poll(ctx, flow.PollURL, flow.PollToken); !errors.Is(err, ErrPending) {
		t.Fatalf("pending Poll() = %v", err)
	}
	ready.Store(true)
	credentials, err := client.Poll(ctx, flow.PollURL, flow.PollToken)
	if err != nil {
		t.Fatal(err)
	}
	account, err := client.VerifyAccount(ctx, credentials)
	if err != nil || account.UserID != "canonical.user" || account.LoginName != "login@example.test" ||
		account.DisplayName != "Carlina User" || account.Capabilities["version"] == nil {
		t.Fatalf("VerifyAccount() = %+v, %v", account, err)
	}
	files, ok := account.Capabilities["files"].(map[string]any)
	if !ok || files["undelete"] != true || files["delete_from_trash"] != false {
		t.Fatalf("VerifyAccount() files capabilities = %#v", account.Capabilities["files"])
	}
	if _, ok := account.Capabilities["core"]; ok {
		t.Fatalf("VerifyAccount() retained raw core capability")
	}
	if err := client.DeleteAppPassword(ctx, credentials.LoginName, credentials.AppPassword); err != nil {
		t.Fatal(err)
	}
	if !deleted.Load() {
		t.Fatal("app password was not deleted")
	}
}

func TestStartFlowRejectsCrossOriginURLs(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writeTestJSON(t, writer, map[string]any{
			"poll":  map[string]string{"token": strings.Repeat("p", 128), "endpoint": "https://attacker.invalid/login/v2/poll"},
			"login": "https://attacker.invalid/login/v2/flow/one",
		})
	}))
	defer server.Close()
	client, err := newLegacyClient(server.URL, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.StartFlow(context.Background()); !errors.Is(err, ErrUnexpectedServer) {
		t.Fatalf("StartFlow() error = %v", err)
	}
}

func TestClientRejectsRedirectOutsideConfiguredBasePath(t *testing.T) {
	t.Parallel()
	var outsideReached atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/nextcloud/index.php/login/v2" {
			http.Redirect(writer, request, "/outside", http.StatusTemporaryRedirect)
			return
		}
		outsideReached.Store(true)
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client, err := newLegacyClient(server.URL+"/nextcloud", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.StartFlow(context.Background()); err == nil {
		t.Fatal("redirect outside the configured base path was accepted")
	}
	if outsideReached.Load() {
		t.Fatal("the outside-path redirect target was contacted")
	}
}

func TestClientRejectsOversizedAndMalformedResponses(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"padding":"` + strings.Repeat("x", maxFlowResponseBytes) + `"}`))
	}))
	defer server.Close()
	client, err := newLegacyClient(server.URL, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.StartFlow(context.Background()); err == nil {
		t.Fatal("oversized flow response was accepted")
	}
	for _, value := range []string{"", " user", "../user", "user/name", "user\nname"} {
		if validateIdentifier(value, 512) == nil {
			t.Errorf("identifier %q was accepted", value)
		}
	}
}

// Only 401 says that the password is wrong. An app password that Nextcloud does not
// know any more is deleted.
func TestOnly401RejectsAPassword(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(status)
		}))
		defer server.Close()
		client, err := newLegacyClient(server.URL, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		password, rejected := []byte("long-enough-app-password"), status == http.StatusUnauthorized
		_, userErr := client.currentUser(t.Context(), "login", password)
		_, capabilitiesErr := client.capabilities(t.Context(), "login", password)
		for request, err := range map[string]error{
			"user": userErr, "files": client.probeDAV(t.Context(), "user", "login", password), "capabilities": capabilitiesErr,
		} {
			if err == nil || errors.Is(err, ErrUnauthorized) != rejected {
				t.Errorf("%s after %d = %v", request, status, err)
			}
		}
		if err := client.DeleteAppPassword(t.Context(), "login", password); (err == nil) != rejected {
			t.Errorf("DeleteAppPassword() after %d = %v", status, err)
		}
	}
}

func TestDeleteAppPasswordRejectsOCSErrorInsideHTTP200(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writeTestJSON(t, writer, map[string]any{
			"ocs": map[string]any{
				"meta": map[string]any{"status": "failure", "statuscode": 403, "message": "denied"},
				"data": []any{},
			},
		})
	}))
	defer server.Close()
	client, err := newLegacyClient(server.URL, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.DeleteAppPassword(context.Background(), "login", []byte("long-enough-app-password")); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("DeleteAppPassword() = %v", err)
	}
}

func TestCanonicalURLAndBoundedTextPreserveUnicodeAndIPv6(t *testing.T) {
	t.Parallel()
	parsed, err := canonicalURL("http://[::1]:80/")
	if err != nil || parsed.String() != "http://[::1]" {
		t.Fatalf("canonicalURL() = %v, %v", parsed, err)
	}
	if value := boundedText("éé", 3); value != "é" {
		t.Fatalf("boundedText() = %q", value)
	}
}

func assertTestAuthentication(t *testing.T, request *http.Request) {
	t.Helper()
	username, password, ok := request.BasicAuth()
	if !ok || username != "login@example.test" || password != strings.Repeat("s", 72) ||
		request.Header.Get("OCS-APIRequest") != "true" {
		t.Errorf("unexpected Nextcloud authentication metadata")
	}
}

func writeOCSTestJSON(t *testing.T, writer http.ResponseWriter, data any) {
	t.Helper()
	writeTestJSON(t, writer, map[string]any{
		"ocs": map[string]any{
			"meta": map[string]any{"status": "ok", "statuscode": 200, "message": "OK"},
			"data": data,
		},
	})
}

func writeTestJSON(t *testing.T, writer http.ResponseWriter, value any) {
	t.Helper()
	if err := json.NewEncoder(writer).Encode(value); err != nil {
		t.Error(err)
	}
}
