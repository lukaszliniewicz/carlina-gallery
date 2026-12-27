package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

type sourceOriginalGalleryStub struct {
	stubGalleryService
	authorize func(context.Context, string, string, string, catalog.ByteRange) (catalog.SourceOriginalAuthorization, bool, error)
}

func (stub *sourceOriginalGalleryStub) AuthorizeSourceOriginal(ctx context.Context, user, asset, revision string,
	requested catalog.ByteRange) (catalog.SourceOriginalAuthorization, bool, error) {
	return stub.authorize(ctx, user, asset, revision, requested)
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
	for _, scenario := range []string{"full", "range", "head", "revoked_after_open", "session_revoked_after_open", "session_replaced_after_open", "revision_replaced", "etag_changed", "name_changed", "size_changed", "mtime_changed", "provider_error"} {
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
			gallery.authorize = func(_ context.Context, user, asset, revision string, actual catalog.ByteRange) (catalog.SourceOriginalAuthorization, bool, error) {
				calls++
				if user != authTestUUID(1) || asset != authTestUUID(12) || revision != authorization.RevisionID || actual != requested {
					t.Fatal("source delivery crossed user, asset, revision or range identity")
				}
				if calls > 1 && scenario == "revoked_after_open" {
					return catalog.SourceOriginalAuthorization{}, false, catalog.ErrNotFound
				}
				current := authorization
				if calls > 1 && scenario == "revision_replaced" {
					current.Delivery.SHA256 = strings.Repeat("b", 64)
				}
				return current, true, nil
			}
			provider := &sourceOriginalProviderStub{open: func(_ context.Context, _ identity.Session,
				binding, object string, input source.OriginalRequest) (source.Original, error) {
				if binding != authorization.SourceID || object != authorization.ObjectID || input.Method != method || input.Range != header {
					t.Fatal("source delivery crossed provider identity, method or range")
				}
				if scenario == "provider_error" {
					return source.Original{}, errors.New("private provider path and response")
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
			delivery, err := openGalleryOriginal(request, Dependencies{Gallery: gallery, Sources: provider, Identity: identityService}, session,
				authorization.RevisionID, requested)
			valid := scenario == "full" || scenario == "range" || scenario == "head"
			if valid {
				if err != nil || delivery.Reader != body || calls != 2 || gallery.originalRevisionCalls != 0 {
					t.Fatalf("authorized source original was not delivered: %v", err)
				}
				_ = delivery.Reader.Close()
			} else if err == nil || (scenario != "provider_error" && !body.closed) || strings.Contains(err.Error(), "private") {
				t.Fatalf("stale or private upstream delivery escaped: %v closed=%t", err, body.closed)
			}
		})
	}
}
