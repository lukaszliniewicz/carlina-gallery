package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

type stubConsents struct {
	err  error
	last string
}

func (stub *stubConsents) Library(_ context.Context, _, libraryID string, providers []string) ([]consents.Provider, error) {
	return []consents.Provider{{Key: "far", Name: "Example", Approvals: []consents.Approval{{Allowed: true}}}}, stub.did("read %s %v", libraryID, providers)
}

func (stub *stubConsents) Give(_ context.Context, _ consents.Actor, libraryID, provider string, uploaded bool, sourceIDs []string) error {
	return stub.did("give %s %s %t %v", libraryID, provider, uploaded, sourceIDs)
}

func (stub *stubConsents) MayDescribe(context.Context, []string, []string) (map[string][]string, error) {
	return map[string][]string{"far": {"l"}}, stub.err
}

func (stub *stubConsents) did(format string, arguments ...any) error {
	stub.last = strings.TrimPrefix(stub.last+", "+fmt.Sprintf(format, arguments...), ", ")
	return stub.err
}

func TestConsentsOfALibrary(t *testing.T) {
	t.Parallel()
	const answer = `{"providers":[{"provider":"far","name":"Example","approvals":[{"source_id":"","allowed":true,"outdated":false,"yours":false}]}]}`
	for name, test := range map[string]struct {
		method, path, body string
		csrf               bool
		err                error
		status             int
		want, last         string
	}{
		"read":                    {"GET", "", "", false, nil, 200, answer, "read l [far]"},
		"give":                    {"PUT", "/far", `{"uploaded":true,"source_ids":["s"]}`, true, nil, 200, answer, "give l far true [s], read l [far]"},
		"from another site":       {"PUT", "/far", `{"uploaded":true,"source_ids":[]}`, false, nil, 403, "", ""},
		"without the uploads":     {"PUT", "/far", `{"source_ids":[]}`, true, nil, 400, "invalid_consent", ""},
		"without sources":         {"PUT", "/far", `{"uploaded":true}`, true, nil, 400, "invalid_consent", ""},
		"of somebody else":        {"PUT", "/far", `{"uploaded":true,"source_ids":[]}`, true, consents.ErrForbidden, 403, "consent_forbidden", "give l far true []"},
		"for an unknown one":      {"PUT", "/near", `{"uploaded":true,"source_ids":[]}`, true, consents.ErrNotFound, 404, "provider_not_found", "give l near true []"},
		"read by somebody else":   {"GET", "", "", false, consents.ErrForbidden, 403, "consent_forbidden", "read l [far]"},
		"when the database fails": {"GET", "", "", false, errors.New("private detail"), 500, "consents_failed", "read l [far]"},
	} {
		stub, entries := &stubConsents{err: test.err}, &stubQueue{}
		handler := New(Dependencies{
			Config: config.Config{Environment: "test", WebDirectory: t.TempDir()}, Identity: authenticatedStub(identity.SystemRoleUser),
			AISettings: &stubAISettings{}, Consents: stub, Queue: entries, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(test.method, "/api/v1/libraries/l/consents"+test.path, test.body, test.csrf))
		if body := response.Body.String(); response.Code != test.status || !strings.Contains(body, test.want) || strings.Contains(body, "private") || stub.last != test.last {
			t.Errorf("%s: %d %s, asked for %q", name, response.Code, body, stub.last)
		}
		if given := test.method == "PUT" && test.status == 200; given != (entries.last == "try far again") {
			t.Errorf("%s: the queue did %q", name, entries.last)
		}
	}
}
