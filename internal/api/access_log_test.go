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
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func TestARequestTheBrowserGaveUpIsNoServerError(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		gaveUp      bool
		err         error
		want, never string
	}{
		"given up": {true, fmt.Errorf("iterate gallery timeline: %w", context.Canceled), "status=499", "level=ERROR"},
		"broken":   {false, errors.New("connection refused"), "level=ERROR", "status=499"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var log bytes.Buffer
			handler := New(Dependencies{
				Config:   config.Config{Environment: "test", WebDirectory: t.TempDir()},
				Identity: authenticatedStub(identity.SystemRoleUser),
				Gallery:  &stubGalleryService{timelineErr: test.err},
				Logger:   slog.New(slog.NewTextHandler(&log, nil)),
				Now:      func() time.Time { return authTestNow },
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.gaveUp {
				cancel()
			}
			request := authenticatedRequest(http.MethodGet, "/api/v1/gallery/timeline", "", false)
			handler.ServeHTTP(httptest.NewRecorder(), request.WithContext(ctx))
			if text := log.String(); !strings.Contains(text, test.want) || strings.Contains(text, test.never) {
				t.Errorf("log = %s, want %q and never %q", text, test.want, test.never)
			}
		})
	}
}
