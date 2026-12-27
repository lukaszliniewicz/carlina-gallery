package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

type reviewPregenerationRouteStub struct {
	calls int
	input catalog.ReviewPregenerationInput
}

func (stub *reviewPregenerationRouteStub) ReplaceReviewPregeneration(_ context.Context, _, _ string, input catalog.ReviewPregenerationInput) error {
	stub.calls++
	stub.input = input
	return nil
}

func (stub *reviewPregenerationRouteStub) ClearReviewPregeneration(context.Context, string, string, int64) error {
	return nil
}

func TestReviewPregenerationRouteRequiresExactRecipeWireField(t *testing.T) {
	t.Parallel()
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &reviewPregenerationRouteStub{}
	handler := New(Dependencies{
		Config:              config.Config{},
		Identity:            identityService,
		ReviewPregeneration: service,
		Logger:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	path := "/api/v1/review/pregeneration"
	valid := `{"generation":1,"targets":[{"asset_id":"` + authTestUUID(101) + `","revision_id":"` + authTestUUID(102) + `","recipe":"lightbox","format":"avif"}]}`
	request := authenticatedRequest(http.MethodPut, path, valid, true)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || service.calls != 1 || service.input.Generation != 1 || len(service.input.Targets) != 1 || service.input.Targets[0].Recipe != "lightbox" {
		t.Fatalf("valid Review request status=%d calls=%d input=%+v body=%s", response.Code, service.calls, service.input, response.Body.String())
	}

	for _, body := range []string{
		`{"generation":2,"targets":[{"asset_id":"` + authTestUUID(101) + `","revision_id":"` + authTestUUID(102) + `","format":"avif"}]}`,
		`{"generation":2,"targets":[{"asset_id":"` + authTestUUID(101) + `","revision_id":"` + authTestUUID(102) + `","recipe":"screen","format":"avif"}]}`,
		`{"generation":2,"targets":[{"asset_id":"` + authTestUUID(101) + `","revision_id":"` + authTestUUID(102) + `","recipe":"lightbox","format":"avif","extra":true}]}`,
	} {
		invalid := httptest.NewRecorder()
		handler.ServeHTTP(invalid, authenticatedRequest(http.MethodPut, path, body, true))
		if invalid.Code != http.StatusBadRequest || !strings.Contains(invalid.Body.String(), `"code":"invalid_review_pregeneration_input"`) {
			t.Fatalf("invalid Review request status=%d body=%s", invalid.Code, invalid.Body.String())
		}
	}
	if service.calls != 1 {
		t.Fatalf("invalid Review requests reached service %d times", service.calls)
	}
}
