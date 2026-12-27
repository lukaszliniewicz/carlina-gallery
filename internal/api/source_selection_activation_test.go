package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

type activationCancelStub struct {
	stubSourceService
	calls            int
	sourceID, workID string
}

func (stub *activationCancelStub) CancelSelectionActivation(_ context.Context, _ identity.Session, sourceID, workID, _ string) (source.SelectionState, error) {
	stub.calls++
	stub.sourceID, stub.workID = sourceID, workID
	return source.SelectionState{}, nil
}

func TestSourceSelectionActivationCancelRoute(t *testing.T) {
	t.Parallel()
	path := "/api/v1/sources/" + authTestUUID(21) + "/selection/activations/" + authTestUUID(22) + "/cancel"
	for _, csrf := range []bool{false, true} {
		stub := &activationCancelStub{}
		mux := http.NewServeMux()
		registerSourceSelectionActivationRoutes(mux, Dependencies{Config: config.Config{Environment: "test"}, Identity: authenticatedStub(identity.SystemRoleUser), Sources: stub, Now: func() time.Time { return authTestNow }})
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, authenticatedRequest(http.MethodPost, path, "", csrf))
		if !csrf {
			if response.Code != http.StatusForbidden || stub.calls != 0 {
				t.Fatal("cancel bypassed CSRF")
			}
			continue
		}
		if response.Code != http.StatusOK || stub.calls != 1 || stub.sourceID != authTestUUID(21) || stub.workID != authTestUUID(22) {
			t.Fatal("cancel did not preserve exact work authority")
		}
	}
}
