package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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
		"given up": {true, fmt.Errorf("list photos: %w", context.Canceled), "status=499", "level=ERROR"},
		"broken":   {false, errors.New("connection refused"), "level=ERROR", "status=499"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var log bytes.Buffer
			handler := New(Dependencies{
				Config:   config.Config{Environment: "test", WebDirectory: t.TempDir()},
				Identity: authenticatedStub(identity.SystemRoleUser),
				Photos:   &stubPhotoLists{err: test.err},
				Logger:   slog.New(slog.NewTextHandler(&log, nil)),
				Now:      func() time.Time { return authTestNow },
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.gaveUp {
				cancel()
			}
			request := authenticatedRequest(http.MethodGet, "/api/v1/photos", "", false)
			handler.ServeHTTP(httptest.NewRecorder(), request.WithContext(ctx))
			if text := log.String(); !strings.Contains(text, test.want) || strings.Contains(text, test.never) {
				t.Errorf("log = %s, want %q and never %q", text, test.want, test.never)
			}
		})
	}
}

func TestTheAddressOfTheDatabaseStaysOutOfTheLog(t *testing.T) {
	t.Parallel()
	_, err := pgconn.Connect(t.Context(), "postgres://somebody@127.0.0.1:1/private?connect_timeout=1")
	if err == nil || !strings.Contains(err.Error(), "somebody") {
		t.Fatalf("connection error = %v", err)
	}
	var log bytes.Buffer
	slog.New(errorFilter{slog.NewTextHandler(&log, nil)}).Error("read something", "request_id", "one", "error", fmt.Errorf("read: %w", err))
	if text := log.String(); !strings.Contains(text, "the database cannot be reached") || !strings.Contains(text, "request_id=one") ||
		strings.Contains(text, "somebody") || strings.Contains(text, "127.0.0.1") {
		t.Fatalf("log = %s", text)
	}
}

func TestTheNamesOfFilesStayOutOfTheLog(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	err := fmt.Errorf("read a preview: %w", &fs.PathError{Op: "open", Path: "/data/previews/anna.jpg", Err: fs.ErrPermission})
	slog.New(errorFilter{slog.NewTextHandler(&log, nil)}).Error("open preview", "request_id", "one", "error", err)
	if text := log.String(); !strings.Contains(text, "permission denied") || strings.Contains(text, "anna") {
		t.Fatalf("log = %s", text)
	}
}
