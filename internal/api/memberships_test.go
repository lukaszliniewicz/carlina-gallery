package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func TestMembershipAdministrationRoutesEnforceAdminAndCSRF(t *testing.T) {
	t.Parallel()
	userHandler := membershipTestHandler(authenticatedStub(identity.SystemRoleUser), &stubAdministration{})
	forbidden := httptest.NewRecorder()
	userHandler.ServeHTTP(forbidden, authenticatedRequest(http.MethodGet, "/api/v1/admin/libraries", "", false))
	if forbidden.Code != http.StatusForbidden {
		t.Fatalf("user status = %d body=%s", forbidden.Code, forbidden.Body.String())
	}

	administration := &stubAdministration{directories: []identity.LibraryDirectory{{
		LibraryID: authTestUUID(8), LibraryKey: "photos", Name: "Photos",
		Members: []identity.LibraryMember{{UserID: authTestUUID(3), DisplayName: "Admin", Role: identity.MembershipRoleOwner}},
	}}}
	adminHandler := membershipTestHandler(authenticatedStub(identity.SystemRoleAdmin), administration)
	listed := httptest.NewRecorder()
	adminHandler.ServeHTTP(listed, authenticatedRequest(http.MethodGet, "/api/v1/admin/libraries", "", false))
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"library_key":"photos"`) {
		t.Fatalf("list status=%d body=%s", listed.Code, listed.Body.String())
	}

	withoutCSRF := httptest.NewRecorder()
	adminHandler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPut,
		"/api/v1/admin/libraries/"+authTestUUID(8)+"/members/"+authTestUUID(9),
		`{"role":"contributor","location_precision":"coarse"}`, false))
	if withoutCSRF.Code != http.StatusForbidden || administration.setCalls != 0 {
		t.Fatalf("without CSRF status=%d calls=%d", withoutCSRF.Code, administration.setCalls)
	}

	updated := httptest.NewRecorder()
	adminHandler.ServeHTTP(updated, authenticatedRequest(http.MethodPut,
		"/api/v1/admin/libraries/"+authTestUUID(8)+"/members/"+authTestUUID(9),
		`{"role":"contributor","location_precision":"coarse"}`, true))
	if updated.Code != http.StatusOK || administration.setCalls != 1 ||
		administration.input.Role != identity.MembershipRoleContributor ||
		administration.input.LocationPrecision != identity.LocationCoarse {
		t.Fatalf("update status=%d calls=%d input=%+v body=%s", updated.Code, administration.setCalls, administration.input, updated.Body.String())
	}

	revoked := httptest.NewRecorder()
	adminHandler.ServeHTTP(revoked, authenticatedRequest(http.MethodDelete,
		"/api/v1/admin/libraries/"+authTestUUID(8)+"/members/"+authTestUUID(9), "", true))
	if revoked.Code != http.StatusNoContent || administration.revokeCalls != 1 {
		t.Fatalf("revoke status=%d calls=%d body=%s", revoked.Code, administration.revokeCalls, revoked.Body.String())
	}
}

func TestLibrariesAreMadeAndRenamed(t *testing.T) {
	t.Parallel()
	const create, rename = "POST /api/v1/admin/libraries", "PUT /api/v1/libraries/l/name"
	for name, test := range map[string]struct {
		role, route, body string
		csrf              bool
		err               error
		status            int
		last              string
	}{
		"made":                      {identity.SystemRoleAdmin, create, `{"name":"Anna","owner_id":"u"}`, true, nil, 201, "create Anna for u"},
		"made in a language":        {identity.SystemRoleAdmin, create, `{"name":"Anna","owner_id":"u","language":"pl"}`, true, nil, 201, "create Anna for u pl"},
		"made by somebody else":     {identity.SystemRoleUser, create, `{"name":"Anna","owner_id":"u"}`, true, nil, 403, ""},
		"made from another site":    {identity.SystemRoleAdmin, create, `{"name":"Anna","owner_id":"u"}`, false, nil, 403, ""},
		"a name that is taken":      {identity.SystemRoleAdmin, create, `{"name":"Anna","owner_id":"u"}`, true, identity.ErrConflict, 409, "create Anna for u"},
		"renamed":                   {identity.SystemRoleUser, rename, `{"name":"Family"}`, true, nil, 204, "rename l to Family"},
		"renamed from another site": {identity.SystemRoleUser, rename, `{"name":"Family"}`, false, nil, 403, ""},
		"renamed without the right": {identity.SystemRoleUser, rename, `{"name":"Family"}`, true, identity.ErrForbidden, 403, "rename l to Family"},
	} {
		administration := &stubAdministration{err: test.err}
		response := httptest.NewRecorder()
		method, path, _ := strings.Cut(test.route, " ")
		membershipTestHandler(authenticatedStub(test.role), administration).ServeHTTP(response, authenticatedRequest(method, path, test.body, test.csrf))
		if response.Code != test.status || administration.last != test.last {
			t.Errorf("%s: %d %s, asked for %q", name, response.Code, response.Body, administration.last)
		}
	}
}

type stubAdministration struct {
	err         error
	last        string
	directories []identity.LibraryDirectory
	setCalls    int
	revokeCalls int
	input       identity.SetMembershipInput
}

func (administration *stubAdministration) ListLibraryDirectory(context.Context, string) ([]identity.LibraryDirectory, error) {
	return administration.directories, nil
}

func (administration *stubAdministration) SetMembership(_ context.Context, _ identity.Session, libraryID, _ string,
	input identity.SetMembershipInput, _ string) (identity.Membership, error) {
	administration.setCalls++
	administration.input = input
	return identity.Membership{LibraryID: libraryID, Role: input.Role, LocationPrecision: input.LocationPrecision}, nil
}

func (administration *stubAdministration) RevokeMembership(context.Context, identity.Session, string, string, string) error {
	administration.revokeCalls++
	return nil
}

func (administration *stubAdministration) CreateLibrary(_ context.Context, _ identity.Session, library identity.NewLibrary, ownerID, _ string) (string, error) {
	administration.last = strings.TrimSpace("create " + library.Name + " for " + ownerID + " " + library.Language)
	return "new", administration.err
}

func (administration *stubAdministration) RenameLibrary(_ context.Context, _ identity.Session, libraryID, name, _ string) error {
	administration.last = "rename " + libraryID + " to " + name
	return administration.err
}

func membershipTestHandler(identityService identity.Service, administration identity.AdministrationService) http.Handler {
	return New(Dependencies{
		Config: config.Config{Environment: "test"}, Identity: identityService, Admin: administration,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
}
