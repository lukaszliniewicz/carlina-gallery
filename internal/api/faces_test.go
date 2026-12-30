package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

type stubFaces struct {
	calls  []string
	actor  settings.Actor
	status faces.Status
	err    error
	topUp  error
}

func (stub *stubFaces) call(name string, actor settings.Actor) error {
	stub.calls, stub.actor = append(stub.calls, name), actor
	return stub.err
}

func (stub *stubFaces) Status(context.Context) (faces.Status, error) { return stub.status, nil }

func (stub *stubFaces) Unsearched(context.Context, string) (int, error) {
	return stub.status.Waiting, nil
}

func (stub *stubFaces) Enabled(context.Context) (bool, error) { return stub.status.Enabled, nil }

func (stub *stubFaces) SetEnabled(_ context.Context, actor settings.Actor, enabled bool) error {
	stub.status.Enabled = enabled
	return stub.call("save", actor)
}

func (stub *stubFaces) RetryFailed(_ context.Context, actor settings.Actor) error {
	return stub.call("retry", actor)
}

func (stub *stubFaces) DeleteAll(_ context.Context, actor settings.Actor) error {
	stub.status = faces.Status{}
	return stub.call("delete", actor)
}

func (stub *stubFaces) TopUp(context.Context) (bool, error) {
	stub.calls = append(stub.calls, "top up")
	return false, stub.topUp
}

func (stub *stubFaces) Lost(_ context.Context, faceID string) error {
	stub.calls = append(stub.calls, "lost "+faceID)
	return stub.err
}

func faceHandler(role string, stub *stubFaces, log io.Writer) http.Handler {
	return New(Dependencies{Identity: authenticatedStub(role), FaceSettings: stub, Logger: slog.New(slog.NewTextHandler(log, nil))})
}

func TestAnAdministratorDecidesAboutFaces(t *testing.T) {
	t.Parallel()
	const path = "/api/v1/admin/settings/faces"
	for _, test := range []struct {
		method, path, body string
		calls              []string
		answer             string
	}{
		{http.MethodGet, path, "", nil, `{"enabled":false,"searched":5,"waiting":7,"failed":2,"faces":9,"by_hand":0}`},
		{http.MethodPut, path, `{"enabled":true}`, []string{"save", "top up"}, `{"enabled":true,"searched":5,"waiting":7,"failed":2,"faces":9,"by_hand":0}`},
		{http.MethodPost, path + "/retry", "", []string{"retry", "top up"}, `{"enabled":false,"searched":5,"waiting":7,"failed":2,"faces":9,"by_hand":0}`},
		{http.MethodDelete, path, "", []string{"delete"}, `{"enabled":false,"searched":0,"waiting":0,"failed":0,"faces":0,"by_hand":0}`},
	} {
		stub := &stubFaces{status: faces.Status{Searched: 5, Waiting: 7, Failed: 2, Faces: 9}}
		administrator := faceHandler(identity.SystemRoleAdmin, stub, io.Discard)
		if refused := serve(faceHandler(identity.SystemRoleUser, stub, io.Discard), authenticatedRequest(test.method, test.path, test.body, true)); refused.Code != http.StatusForbidden || len(stub.calls) != 0 {
			t.Errorf("%s %s by a member: status=%d calls=%v", test.method, test.path, refused.Code, stub.calls)
		}
		if test.method != http.MethodGet {
			if refused := serve(administrator, authenticatedRequest(test.method, test.path, test.body, false)); refused.Code != http.StatusForbidden || len(stub.calls) != 0 {
				t.Errorf("%s %s without a CSRF token: status=%d calls=%v", test.method, test.path, refused.Code, stub.calls)
			}
		}
		response := serve(administrator, authenticatedRequest(test.method, test.path, test.body, true))
		if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != test.answer || !slices.Equal(stub.calls, test.calls) ||
			response.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s: status=%d calls=%v body=%s", test.method, test.path, response.Code, stub.calls, response.Body)
		}
		if test.method != http.MethodGet && stub.actor.UserID == "" {
			t.Errorf("%s %s: nobody did it", test.method, test.path)
		}
	}

	stub := &stubFaces{}
	for _, body := range []string{`{}`, `{"enabled":null}`, `{"enabled":"yes"}`, `{"enabled":true,"detector":"mine"}`} {
		if response := serve(faceHandler(identity.SystemRoleAdmin, stub, io.Discard), authenticatedRequest(http.MethodPut, path, body, true)); response.Code != http.StatusBadRequest || len(stub.calls) != 0 {
			t.Errorf("%s: status=%d calls=%v", body, response.Code, stub.calls)
		}
	}
	for err, want := range map[error]int{settings.ErrForbidden: http.StatusForbidden, errors.New("no database"): http.StatusServiceUnavailable} {
		stub := &stubFaces{err: err}
		var log bytes.Buffer
		response := serve(faceHandler(identity.SystemRoleAdmin, stub, &log), authenticatedRequest(http.MethodDelete, path, "", true))
		if response.Code != want || strings.Contains(response.Body.String(), "database") {
			t.Errorf("%v: status=%d body=%s", err, response.Code, response.Body)
		}
	}
}
