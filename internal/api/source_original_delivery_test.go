package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

type sourceOriginalGalleryStub struct {
	stubGalleryService
	authorize func(context.Context, string, string, catalog.ByteRange) (catalog.SourceOriginalAuthorization, bool, error)
}

func (stub *sourceOriginalGalleryStub) AuthorizeSourceOriginal(ctx context.Context, user, asset string,
	requested catalog.ByteRange) (catalog.SourceOriginalAuthorization, bool, error) {
	return stub.authorize(ctx, user, asset, requested)
}

type sourceOriginalProviderStub struct {
	source.Service
	open func(context.Context, identity.Session, string, string, source.OriginalRequest) (source.Original, error)
}

func (stub *sourceOriginalProviderStub) OpenOriginal(ctx context.Context, session identity.Session,
	binding, object string, request source.OriginalRequest) (source.Original, error) {
	return stub.open(ctx, session, binding, object, request)
}

type sourceOriginalBody struct {
	io.Reader
	closed bool
}

func (body *sourceOriginalBody) Close() error { body.closed = true; return nil }

type sourceOriginalIdentityStub struct {
	identity.Service
	session identity.Session
	err     error
}

func (stub *sourceOriginalIdentityStub) ResolveSession(_ context.Context, token string) (identity.Session, error) {
	if token != "source-original-test-session" {
		return identity.Session{}, identity.ErrUnauthenticated
	}
	return stub.session, stub.err
}

func TestSourceOriginalDeliveryPinsRevisionAcrossProviderOpen(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"full", "range", "head", "revoked_after_open", "session_revoked_after_open", "session_replaced_after_open", "revision_replaced", "content_replaced", "etag_changed", "name_changed", "size_changed", "mtime_changed"} {
		t.Run(scenario, func(t *testing.T) {
			body := &sourceOriginalBody{Reader: strings.NewReader("original")}
			authorization := catalog.SourceOriginalAuthorization{
				RevisionID: authTestUUID(13), SourceID: authTestUUID(10), ObjectID: authTestUUID(11), ETag: `"v1"`,
				Delivery: catalog.Delivery{Filename: "fixture.jpg", MediaType: "image/jpeg", Bytes: 8,
					Length: 8, SHA256: strings.Repeat("a", 64), Original: true},
			}
			method, header := http.MethodGet, ""
			requested := catalog.ByteRange{}
			if scenario == "range" {
				header = "bytes=2-4"
				requested = catalog.ByteRange{Present: true, Start: 2, End: 4}
				authorization.Delivery.Offset, authorization.Delivery.Length = 2, 3
				body.Reader = strings.NewReader("igi")
			}
			if scenario == "head" {
				method = http.MethodHead
				body.Reader = strings.NewReader("")
			}
			request := httptest.NewRequest(method, "/original", nil)
			request.SetPathValue("assetID", authTestUUID(12))
			request.Header.Set("Range", header)
			request.AddCookie(&http.Cookie{Name: sessionCookieName(false), Value: "source-original-test-session"})
			session := identity.Session{ID: authTestUUID(2), User: identity.User{ID: authTestUUID(1)}}
			identityService := &sourceOriginalIdentityStub{session: session}
			calls := 0
			gallery := &sourceOriginalGalleryStub{}
			gallery.authorize = func(_ context.Context, user, asset string, actual catalog.ByteRange) (catalog.SourceOriginalAuthorization, bool, error) {
				calls++
				if user != authTestUUID(1) || asset != authTestUUID(12) || actual != requested {
					t.Fatal("source delivery crossed user, asset or range identity")
				}
				if calls > 1 && scenario == "revoked_after_open" {
					return catalog.SourceOriginalAuthorization{}, false, catalog.ErrNotFound
				}
				current := authorization
				if calls > 1 && scenario == "revision_replaced" {
					current.RevisionID = authTestUUID(14)
				}
				if calls > 1 && scenario == "content_replaced" {
					current.Delivery.SHA256 = strings.Repeat("b", 64)
				}
				return current, true, nil
			}
			provider := &sourceOriginalProviderStub{open: func(_ context.Context, _ identity.Session,
				binding, object string, input source.OriginalRequest) (source.Original, error) {
				if binding != authorization.SourceID || object != authorization.ObjectID || input.Method != method || input.Range != header {
					t.Fatal("source delivery crossed provider identity, method or range")
				}
				original := source.Original{Body: body, Name: "fixture.jpg", MediaType: "image/jpeg", ETag: `"v1"`,
					StatusCode: http.StatusOK, ContentLength: 8, TotalLength: 8}
				switch scenario {
				case "range":
					original.StatusCode, original.ContentLength, original.ContentRange = http.StatusPartialContent, 3, "bytes 2-4/8"
				case "etag_changed":
					original.ETag = `"v2"`
				case "name_changed":
					original.Name = "replacement.jpg"
				case "size_changed":
					original.TotalLength = 9
				case "mtime_changed":
					changed := time.Unix(1234, 0).UTC()
					original.ModifiedAt = &changed
				case "session_revoked_after_open":
					identityService.err = identity.ErrUnauthenticated
				case "session_replaced_after_open":
					identityService.session.ID = authTestUUID(3)
				}
				return original, nil
			}}
			delivery, err := openGalleryOriginal(request, Dependencies{Gallery: gallery, Sources: provider, Identity: identityService}, session, requested)
			valid := scenario == "full" || scenario == "range" || scenario == "head"
			if valid {
				if err != nil || delivery.Reader != body || calls != 2 {
					t.Fatalf("authorized source original was not delivered: %v", err)
				}
				_ = delivery.Reader.Close()
			} else if !errors.Is(err, catalog.ErrNotFound) || !body.closed {
				t.Fatalf("a stale delivery escaped: %v closed=%t", err, body.closed)
			}
		})
	}
}

func TestAnOriginalOfASourceThatDoesNotAnswer(t *testing.T) {
	t.Parallel()
	silence := &url.Error{Op: "Get", URL: "https://cloud.example.com/remote.php/dav/files/anna/a.jpg", Err: errors.New("connection refused")}
	for name, test := range map[string]struct {
		err    error
		status int
		logged string
	}{
		"down":      {fmt.Errorf("%w: %w", source.ErrRemote, silence), http.StatusBadGateway, "connection refused"},
		"slow":      {context.DeadlineExceeded, http.StatusGatewayTimeout, "deadline exceeded"},
		"unknown":   {errors.New("something else"), http.StatusInternalServerError, "something else"},
		"cancelled": {context.Canceled, http.StatusServiceUnavailable, ""},
		"changed":   {source.ErrChanged, http.StatusNotFound, ""},
		"forbidden": {source.ErrForbidden, http.StatusNotFound, ""},
	} {
		var log strings.Builder
		path := "/api/v1/gallery/assets/" + authTestUUID(12) + "/original"
		response := httptest.NewRecorder()
		New(Dependencies{Config: config.Config{Environment: "test"}, Identity: authenticatedStub(identity.SystemRoleUser),
			Gallery: &sourceOriginalGalleryStub{authorize: func(context.Context, string, string, catalog.ByteRange) (catalog.SourceOriginalAuthorization, bool, error) {
				return catalog.SourceOriginalAuthorization{}, true, nil
			}},
			Sources: &sourceOriginalProviderStub{open: func(context.Context, identity.Session, string, string, source.OriginalRequest) (source.Original, error) {
				return source.Original{}, test.err
			}},
			Logger: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelWarn})), Now: func() time.Time { return authTestNow },
		}).ServeHTTP(response, authenticatedRequest(http.MethodGet, path, "", false))
		if response.Code != test.status || strings.Contains(response.Body.String(), "refused") || strings.Contains(response.Body.String(), "something") {
			t.Errorf("%s: status %d, %s", name, response.Code, response.Body)
		}
		if line := log.String(); (line == "") != (test.logged == "") || !strings.Contains(line, test.logged) || strings.Contains(line, "anna") {
			t.Errorf("%s: the log says %q, want %q", name, line, test.logged)
		}
	}
}

// The file changed while it was sent. The browser has to notice that the download
// is not complete.
func TestAnOriginalThatEndsEarlyIsCutOff(t *testing.T) {
	t.Parallel()
	gallery := &sourceOriginalGalleryStub{authorize: func(_ context.Context, _, _ string, _ catalog.ByteRange) (catalog.SourceOriginalAuthorization, bool, error) {
		return catalog.SourceOriginalAuthorization{ETag: `"v1"`, Delivery: catalog.Delivery{Filename: "photo.jpg", MediaType: "image/jpeg", Bytes: 8, Length: 8}}, true, nil
	}}
	provider := &sourceOriginalProviderStub{open: func(context.Context, identity.Session, string, string, source.OriginalRequest) (source.Original, error) {
		return source.Original{Name: "photo.jpg", MediaType: "image/jpeg", ETag: `"v1"`, StatusCode: http.StatusOK, ContentLength: 8, TotalLength: 8,
			Body: io.NopCloser(io.MultiReader(strings.NewReader("origina"), iotest.ErrReader(source.ErrChanged)))}, nil
	}}
	server := httptest.NewServer(New(Dependencies{Config: config.Config{Environment: "test"}, Identity: authenticatedStub(identity.SystemRoleUser),
		Gallery: gallery, Sources: provider, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return authTestNow }}))
	defer server.Close()
	path := "/api/v1/gallery/assets/" + authTestUUID(12) + "/original"
	request, err := http.NewRequest(http.MethodGet, server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header = authenticatedRequest(http.MethodGet, path, "", false).Header
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close() //nolint:errcheck
	if content, err := io.ReadAll(response.Body); response.StatusCode != http.StatusOK || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("status %d, %q, %v, want an incomplete download", response.StatusCode, content, err)
	}
}
