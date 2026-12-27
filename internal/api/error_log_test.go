package api

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An administrator can only find out why something answers 500 or 503 from
// the log.
func TestServerFailuresAreLoggedWithTheirCause(t *testing.T) {
	t.Parallel()
	cause := errors.New("the table is missing")
	for name, write := range map[string]func(http.ResponseWriter, *http.Request, Dependencies){
		"retention policy": func(w http.ResponseWriter, r *http.Request, d Dependencies) {
			writeRetentionPolicyServiceError(w, r, d, "read", cause)
		},
		"retention hold": func(w http.ResponseWriter, r *http.Request, d Dependencies) {
			writeRetentionHoldServiceError(w, r, d, "read", cause)
		},
		"managed purge": func(w http.ResponseWriter, r *http.Request, d Dependencies) {
			writeManagedPurgeServiceError(w, r, d, "read", cause)
		},
		"taxonomy": func(w http.ResponseWriter, r *http.Request, d Dependencies) {
			writeTaxonomyServiceError(w, r, d, "read", cause)
		},
		"onboarding": func(w http.ResponseWriter, r *http.Request, d Dependencies) {
			writeOnboardingError(w, r, d, cause)
		},
		"panic": func(w http.ResponseWriter, r *http.Request, d Dependencies) {
			recoverPanics(d.Logger, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				panic(cause)
			})).ServeHTTP(w, r)
		},
	} {
		var log bytes.Buffer
		response := httptest.NewRecorder()
		write(response, httptest.NewRequest(http.MethodGet, "/", nil), Dependencies{Logger: slog.New(slog.NewTextHandler(&log, nil))})
		if response.Code < http.StatusInternalServerError || strings.Contains(response.Body.String(), cause.Error()) {
			t.Errorf("%s: status=%d body=%s", name, response.Code, response.Body.String())
		}
		if !strings.Contains(log.String(), cause.Error()) {
			t.Errorf("%s: the log has no cause: %s", name, log.String())
		}
		if name == "panic" && !strings.Contains(log.String(), "error_log_test.go") {
			t.Errorf("the log has no stack: %s", log.String())
		}
	}
}
