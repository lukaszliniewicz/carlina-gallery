package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

type failingTimeZones struct {
	identity.TimeZoneService
	err error
}

func (zones failingTimeZones) SetTimeZone(context.Context, identity.Session, string, string, string) error {
	return zones.err
}

func TestATimeZoneIsSavedAlsoIfDatesFollowLater(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		err    error
		status int
		logged string
	}{
		"saved":              {nil, http.StatusNoContent, ""},
		"dates follow later": {fmt.Errorf("%w: %w", identity.ErrDatesLater, errors.New("no connection")), http.StatusNoContent, "change the dates of photos"},
		"not saved":          {errors.New("no connection"), http.StatusInternalServerError, "change the time zone"},
		"unknown":            {identity.ErrInvalidInput, http.StatusBadRequest, ""},
	} {
		var log bytes.Buffer
		handler := New(Dependencies{
			Identity: authenticatedStub(identity.SystemRoleUser), TimeZones: failingTimeZones{err: test.err}, Logger: slog.New(slog.NewTextHandler(&log, nil)),
		})
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPut, "/api/v1/libraries/library/time-zone", `{"time_zone":"Europe/Warsaw"}`, true))
		if response.Code != test.status || !strings.Contains(log.String(), test.logged) {
			t.Errorf("%s: %d %s, log %q", name, response.Code, response.Body, log.String())
		}
	}
}
