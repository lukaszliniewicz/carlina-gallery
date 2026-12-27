package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

type eligibilityRouteStub struct {
	directAnalysisRouteStub
	calls int
	input analysis.ProcessingEligibilityInput
	actor analysis.HumanActor
}

func (stub *eligibilityRouteStub) EligibleAssets(_ context.Context, actor analysis.HumanActor, input analysis.ProcessingEligibilityInput) (analysis.ProcessingEligibility, error) {
	stub.calls++
	stub.actor, stub.input = actor, input
	return analysis.ProcessingEligibility{EligibleAssetIDs: input.AssetIDs}, nil
}

func TestAnalysisProcessingEligibilityRoute(t *testing.T) {
	t.Parallel()
	path := "/api/v1/libraries/" + authTestUUID(8) + "/analysis/eligible-assets"
	body := `{"asset_ids":["` + authTestUUID(30) + `"],"source_binding_ids":["` + authTestUUID(31) + `"],"allow_managed":false}`
	for _, test := range []struct {
		name, body    string
		csrf          bool
		status, calls int
	}{
		{"no csrf", body, false, http.StatusForbidden, 0},
		{"metadata", body, true, http.StatusOK, 1},
		{"unknown field", `{"asset_ids":[],"approve_external_processing":true}`, true, http.StatusBadRequest, 0},
		{"oversize", strings.Repeat(" ", (16<<10)+1), true, http.StatusBadRequest, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			stub := &eligibilityRouteStub{}
			mux := http.NewServeMux()
			registerAnalysisProcessingEligibilityRoute(mux, Dependencies{Config: config.Config{Environment: "test"}, Identity: authenticatedStub(identity.SystemRoleUser), DirectAnalysis: stub, Now: func() time.Time { return authTestNow }})
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, authenticatedRequest(http.MethodPost, path, test.body, test.csrf))
			if response.Code != test.status || stub.calls != test.calls {
				t.Fatalf("status=%d calls=%d", response.Code, stub.calls)
			}
			if response.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("eligibility response is cacheable")
			}
			if stub.calls == 1 && (stub.input.LibraryID != authTestUUID(8) || len(stub.input.AssetIDs) != 1 || stub.input.AssetIDs[0] != authTestUUID(30) || len(stub.input.SourceBindingIDs) != 1 || stub.input.SourceBindingIDs[0] != authTestUUID(31) || stub.input.AllowManaged || stub.actor.UserID == "" || stub.actor.SessionID == "") {
				t.Fatalf("metadata authority was not forwarded: %+v", stub.input)
			}
		})
	}
}
