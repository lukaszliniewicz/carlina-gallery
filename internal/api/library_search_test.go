package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

func TestSemanticSearchGateLimitsPerUserAndConcurrency(t *testing.T) {
	t.Parallel()
	now := authTestNow
	gate := newSemanticSearchGate(1, 1, func() time.Time { return now })
	release, retry, accepted := gate.acquire(authTestUUID(1))
	if !accepted || retry != "" {
		t.Fatalf("first acquire accepted=%t retry=%q", accepted, retry)
	}
	if _, retry, accepted := gate.acquire(authTestUUID(2)); accepted || retry != "1" {
		t.Fatalf("concurrent acquire accepted=%t retry=%q", accepted, retry)
	}
	release()
	if _, retry, accepted := gate.acquire(authTestUUID(1)); accepted || retry != "60" {
		t.Fatalf("rate acquire accepted=%t retry=%q", accepted, retry)
	}
	now = now.Add(time.Minute)
	release, _, accepted = gate.acquire(authTestUUID(1))
	if !accepted {
		t.Fatal("acquire after window was rejected")
	}
	release()
}

type stubLibrarySearch struct {
	calls  []string
	status search.LibrarySearch
	err    error
}

func (stub *stubLibrarySearch) note(format string, arguments ...any) error {
	stub.calls = append(stub.calls, fmt.Sprintf(format, arguments...))
	return stub.err
}

func (stub *stubLibrarySearch) Library(_ context.Context, userID, libraryID string) (search.LibrarySearch, error) {
	return stub.status, stub.note("read %s %s", userID, libraryID)
}

func (stub *stubLibrarySearch) SetLibrary(_ context.Context, actor search.Actor, libraryID string, enabled bool) error {
	return stub.note("set %s %s %t", actor.UserID, libraryID, enabled)
}

func (stub *stubLibrarySearch) Allow(_ context.Context, actor search.Actor, libraryID, spaceID string, uploaded bool, sourceIDs []string) error {
	return stub.note("allow %s %s %s %t %v", actor.UserID, libraryID, spaceID, uploaded, sourceIDs)
}

func (stub *stubLibrarySearch) RetryFailed(_ context.Context, actor search.Actor, libraryID string) error {
	return stub.note("retry %s %s", actor.UserID, libraryID)
}

func TestLibrarySearchSettings(t *testing.T) {
	t.Parallel()
	library, space, source := authTestUUID(8), authTestUUID(30), authTestUUID(40)
	route := "/api/v1/libraries/" + library + "/search"
	user := authenticatedStub(identity.SystemRoleUser).session.User.ID
	for name, test := range map[string]struct {
		method, path, body string
		err                error
		status             int
		call               string
	}{
		"read":                   {http.MethodGet, "", "", nil, http.StatusOK, "read " + user + " " + library},
		"switch on":              {http.MethodPut, "", `{"enabled":true}`, nil, http.StatusOK, "set " + user + " " + library + " true"},
		"no choice":              {http.MethodPut, "", `{}`, nil, http.StatusBadRequest, ""},
		"unknown field":          {http.MethodPut, "", `{"enabled":true,"model":"x"}`, nil, http.StatusBadRequest, ""},
		"allow":                  {http.MethodPut, "/models/" + space, `{"uploaded":true,"source_ids":["` + source + `"]}`, nil, http.StatusOK, "allow " + user + " " + library + " " + space + " true [" + source + "]"},
		"allow without a choice": {http.MethodPut, "/models/" + space, `{"source_ids":[]}`, nil, http.StatusBadRequest, ""},
		"allow without a list":   {http.MethodPut, "/models/" + space, `{"uploaded":true}`, nil, http.StatusBadRequest, ""},
		"retry":                  {http.MethodPost, "/retry", `{}`, nil, http.StatusOK, "retry " + user + " " + library},
		"forbidden":              {http.MethodPut, "", `{"enabled":true}`, search.ErrForbidden, http.StatusForbidden, "set " + user + " " + library + " true"},
		"another model by now":   {http.MethodPut, "/models/" + space, `{"uploaded":true,"source_ids":[]}`, search.ErrConflict, http.StatusConflict, "allow " + user + " " + library + " " + space + " true []"},
		"broken":                 {http.MethodGet, "", "", errors.New("private detail"), http.StatusInternalServerError, "read " + user + " " + library},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stub := &stubLibrarySearch{status: search.LibrarySearch{Enabled: true, Models: []search.LibraryModel{}}, err: test.err}
			handler := librarySearchTestHandler(stub)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(test.method, route+test.path, test.body, test.method != http.MethodGet))
			if response.Code != test.status || strings.Contains(response.Body.String(), "private") {
				t.Fatalf("status = %d, body = %s, want %d", response.Code, response.Body.String(), test.status)
			}
			if test.call == "" && len(stub.calls) != 0 || test.call != "" && (len(stub.calls) == 0 || stub.calls[0] != test.call) {
				t.Fatalf("calls = %q, want %q first", stub.calls, test.call)
			}
			if response.Code == http.StatusOK && strings.TrimSpace(response.Body.String()) != `{"enabled":true,"paused":false,"models":[]}` {
				t.Fatalf("body = %s", response.Body.String())
			}
			if test.method == http.MethodGet {
				return
			}
			stub.calls = nil
			response = httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(test.method, route+test.path, test.body, false))
			if response.Code != http.StatusForbidden || len(stub.calls) != 0 {
				t.Fatalf("without a CSRF token: status = %d, calls = %q", response.Code, stub.calls)
			}
		})
	}
}

func librarySearchTestHandler(service LibrarySearch) http.Handler {
	return New(Dependencies{
		Config: config.Config{Environment: "test"}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Identity: authenticatedStub(identity.SystemRoleUser), LibrarySearch: service, Now: func() time.Time { return authTestNow },
	})
}
