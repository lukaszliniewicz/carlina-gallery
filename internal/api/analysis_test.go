package api

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

type analysisRouteStub struct {
	analysis.Service
	calls int
	actor analysis.Actor
	human analysis.HumanActor
	err   error
}

func (s *analysisRouteStub) Context(_ context.Context, a analysis.Actor) (analysis.AccessContext, error) {
	s.calls++
	s.actor = a
	return analysis.AccessContext{Destination: "test-framework"}, s.err
}
func (s *analysisRouteStub) Input(context.Context, analysis.Actor, analysis.InputRequest) (analysis.Image, error) {
	s.calls++
	return analysis.Image{ItemID: "opaque-item", SHA256: strings.Repeat("a", 64), Width: 32, Height: 24, Data: []byte("jpeg-test-bytes")}, s.err
}
func (s *analysisRouteStub) WriteReview(_ context.Context, a analysis.HumanActor, in analysis.ReviewInput) (analysis.Review, error) {
	s.calls++
	s.human = a
	return analysis.Review{Generation: 1, Input: in}, s.err
}

const analysisTestToken = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func analysisRequest(path, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+analysisTestToken)
	r.Header.Set("Content-Type", "application/json")
	return r
}
func TestAnalysisRoutesSeparateBearerAndBrowserAuthority(t *testing.T) {
	service := &analysisRouteStub{}
	handler := New(Dependencies{Analysis: service, Identity: authenticatedStub(identity.SystemRoleUser)})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, analysisRequest("/api/v1/analysis/context", `{}`))
	expected, _ := analysis.ActorForToken(analysisTestToken)
	if response.Code != 200 || service.calls != 1 || service.actor != expected || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d calls=%d", response.Code, service.calls)
	}
	for _, name := range []string{"cookie-only", "duplicate", "invalid"} {
		t.Run(name, func(t *testing.T) {
			r := analysisRequest("/api/v1/analysis/context", `{}`)
			switch name {
			case "cookie-only":
				r = authenticatedRequest(http.MethodPost, "/api/v1/analysis/context", `{}`, true)
			case "duplicate":
				r.Header.Add("Authorization", "Bearer "+analysisTestToken)
			case "invalid":
				r.Header.Set("Authorization", "Bearer secret-private-value")
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != 401 || service.calls != 1 {
				t.Fatalf("status=%d calls=%d", w.Code, service.calls)
			}
		})
	}
	asset := authTestUUID(90)
	revision := authTestUUID(91)
	path := "/api/v1/gallery/assets/" + asset + "/analysis-review"
	body := `{"revision_id":"` + revision + `","expected_generation":0,"request_key":"review-1","blocked_node_ids":[],"blocked_landmark_names":[]}`
	for _, csrf := range []bool{false, true} {
		r := authenticatedRequest(http.MethodPut, path, body, csrf)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		want := 403
		if csrf {
			want = 200
		}
		if w.Code != want {
			t.Fatalf("csrf=%t status=%d body=%s", csrf, w.Code, w.Body.String())
		}
	}
	if service.human.UserID == "" || service.human.SessionID == "" || service.human.CSRFHash == "" || service.human.RequestID == "" {
		t.Fatal("incomplete human authority")
	}
	r := analysisRequest(path, body)
	r.Method = http.MethodPut
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatalf("bearer review status=%d", w.Code)
	}
}
func TestAnalysisRoutesRejectNonExactBodiesAndHideErrors(t *testing.T) {
	service := &analysisRouteStub{}
	var logs bytes.Buffer
	handler := New(Dependencies{Analysis: service, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	for _, body := range []string{`null`, `[]`, `{"extra":true}`, `{} {}`, `{"a":1,"a":2}`, strings.Repeat(" ", int(analysis.MaxRequestBytes)+1)} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, analysisRequest("/api/v1/analysis/context", body))
		if (w.Code != 400 && w.Code != 413) || service.calls != 0 {
			t.Fatalf("status=%d calls=%d", w.Code, service.calls)
		}
	}
	service.err = errors.New("private-source-path bearer-token provider-response")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, analysisRequest("/api/v1/analysis/context", `{}`))
	for _, secret := range []string{"private-source-path", "bearer-token", "provider-response", analysisTestToken} {
		if strings.Contains(w.Body.String()+logs.String(), secret) {
			t.Fatalf("leaked %q", secret)
		}
	}
	if w.Code != 500 {
		t.Fatalf("status=%d", w.Code)
	}
	service.err = nil
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, analysisRequest("/api/v1/analysis/input", `{}`))
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/jpeg" || w.Header().Get("X-Carlina-Item-ID") != "opaque-item" || w.Header().Get("Content-Disposition") != "" || w.Body.String() != "jpeg-test-bytes" {
		t.Fatal("image envelope mismatch")
	}
}
