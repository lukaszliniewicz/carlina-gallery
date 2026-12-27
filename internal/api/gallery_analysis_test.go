package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

type galleryAnalysisRouteStub struct {
	analysis.Service
	calls  int
	actor  analysis.HumanActor
	target analysis.ReviewTarget
	err    error
}

func (s *galleryAnalysisRouteStub) AssetAnalysis(_ context.Context, a analysis.HumanActor, target analysis.ReviewTarget) (analysis.GalleryAssetAnalysis, error) {
	s.calls++
	s.actor = a
	s.target = target
	return analysis.GalleryAssetAnalysis{AssetID: target.AssetID, RevisionID: target.RevisionID, Components: map[analysis.Component]analysis.ComponentResult{}, Provenance: map[analysis.Component]analysis.ComponentProvenance{}, Tags: []analysis.GalleryAnalysisTag{}, BlockedTags: []analysis.BlockedAnalysisTag{}}, s.err
}
func TestGalleryAnalysisRouteSessionValidationAndPrivacy(t *testing.T) {
	path := "/api/v1/gallery/assets/" + authTestUUID(90) + "/analysis"
	for _, test := range []struct {
		name, query              string
		authenticated, available bool
		err                      error
		want                     int
	}{
		{name: "member", query: "?revision_id=" + authTestUUID(91), authenticated: true, available: true, want: 200},
		{name: "missing session", query: "?revision_id=" + authTestUUID(91), available: true, want: 401},
		{name: "missing dependency", query: "?revision_id=" + authTestUUID(91), authenticated: true, want: 503},
		{name: "invalid revision", query: "?revision_id=bad", authenticated: true, available: true, want: 400},
		{name: "duplicate revision", query: "?revision_id=" + authTestUUID(91) + "&revision_id=" + authTestUUID(91), authenticated: true, available: true, want: 400},
		{name: "extra query", query: "?revision_id=" + authTestUUID(91) + "&unexpected=1", authenticated: true, available: true, want: 400},
		{name: "stale projection", query: "?revision_id=" + authTestUUID(91), authenticated: true, available: true, err: analysis.ErrConflict, want: 409},
		{name: "private failure", query: "?revision_id=" + authTestUUID(91), authenticated: true, available: true, err: errors.New("private source path and response"), want: 500},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &galleryAnalysisRouteStub{err: test.err}
			d := Dependencies{Identity: authenticatedStub(identity.SystemRoleUser)}
			if test.available {
				d.Analysis = service
			}
			mux := http.NewServeMux()
			registerGalleryAnalysisRoute(mux, d)
			req := httptest.NewRequest(http.MethodGet, path+test.query, nil)
			if test.authenticated {
				req = authenticatedRequest(http.MethodGet, path+test.query, "", false)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != test.want || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "private source") {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if test.want == 200 && (service.actor.UserID == "" || service.actor.SessionID == "" || service.actor.CSRFHash == "" || service.target.RevisionID != authTestUUID(91)) {
				t.Fatal("reader authority not supplied")
			}
		})
	}
}
