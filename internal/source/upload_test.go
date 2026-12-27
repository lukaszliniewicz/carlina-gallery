package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
)

func TestBuildNextcloudUploadTargetNormalizesAndRequiresActiveSelection(t *testing.T) {
	t.Parallel()
	selection := mustCompileSelection(t, SelectionDefinition{
		Name: "Upload selection", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
		Rules: []SelectionRule{{Action: SelectionExclude, Matcher: SelectionMatchPrefix, Pattern: "/excluded"}},
	})
	authority := nextcloudUploadAuthority{
		destinationID:       nextcloudUploadDestinationPrefix + "00000000-0000-4000-8000-000000000001",
		sourceBindingID:     "00000000-0000-4000-8000-000000000001",
		libraryID:           "00000000-0000-4000-8000-000000000002",
		rootPath:            "/Photos",
		authorityRevision:   3,
		selectionPolicyID:   "00000000-0000-4000-8000-000000000003",
		selectionGeneration: 2,
		selectionDigest:     selection.Digest(),
		selection:           selection,
	}
	target, err := buildNextcloudUploadTarget(authority, NextcloudUploadTargetInput{
		DestinationID: authority.destinationID, RelativeChild: "/2026/Summer", Filename: "Lake.jpg",
	})
	if err != nil {
		t.Fatal(err)
	}
	if target.ParentPath != "/Photos/2026/Summer" || target.FinalPath != "/Photos/2026/Summer/Lake.jpg" ||
		target.SelectionGeneration != 2 || target.SelectionDigest != selection.Digest() {
		t.Fatalf("target = %+v", target)
	}
	for _, input := range []NextcloudUploadTargetInput{
		{DestinationID: authority.destinationID, RelativeChild: "/../outside", Filename: "Lake.jpg"},
		{DestinationID: authority.destinationID, RelativeChild: "/%2e%2e", Filename: "Lake.jpg"},
		{DestinationID: authority.destinationID, RelativeChild: "/.carlina-upload-work", Filename: "Lake.jpg"},
		{DestinationID: authority.destinationID, RelativeChild: "/2026", Filename: ".carlina-upload-work"},
		{DestinationID: authority.destinationID, RelativeChild: "/2026", Filename: "Lake%2Ejpg"},
	} {
		_, err := buildNextcloudUploadTarget(authority, input)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("buildNextcloudUploadTarget(%+v) = %v", input, err)
		}
	}
	excluded, err := buildNextcloudUploadTarget(authority, NextcloudUploadTargetInput{
		DestinationID: authority.destinationID, RelativeChild: "/excluded", Filename: "Lake.jpg",
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("buildNextcloudUploadTarget(excluded) = %v, want ErrForbidden", err)
	}
	if classified := classifyNextcloudUploadReconcileTargetError(err); !errors.Is(classified, ErrConflict) {
		t.Fatalf("classifyNextcloudUploadReconcileTargetError(excluded) = %v, want ErrConflict", classified)
	}
	if classified := classifyNextcloudUploadReconcileTargetError(ErrForbidden); !errors.Is(classified, ErrForbidden) {
		t.Fatalf("classifyNextcloudUploadReconcileTargetError(ErrForbidden) = %v", classified)
	}
	if excluded != (NextcloudUploadTarget{}) {
		t.Fatalf("excluded target = %+v", excluded)
	}
	if classified := classifyNextcloudUploadReconcileTargetError(ErrInvalidInput); !errors.Is(classified, ErrInvalidInput) {
		t.Fatalf("classifyNextcloudUploadReconcileTargetError(ErrInvalidInput) = %v", classified)
	}
}

func TestPublishNextcloudUploadUsesOnlyClosedTargetFacts(t *testing.T) {
	t.Parallel()
	target := NextcloudUploadTarget{
		DestinationID:       nextcloudUploadDestinationPrefix + "00000000-0000-4000-8000-000000000001",
		SourceBindingID:     "00000000-0000-4000-8000-000000000001",
		LibraryID:           "00000000-0000-4000-8000-000000000002",
		RelativeChild:       "/2026",
		Filename:            "Lake.jpg",
		ParentPath:          "/Photos/2026",
		FinalPath:           "/Photos/2026/Lake.jpg",
		AuthorityRevision:   1,
		SelectionPolicyID:   "00000000-0000-4000-8000-000000000003",
		SelectionGeneration: 1,
		SelectionDigest:     "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	publisher := &uploadPublisherFake{}
	credential := identity.ConnectorCredential{
		Account:   identity.ConnectorAccount{ID: "00000000-0000-4000-8000-000000000004", Provider: "nextcloud", State: "active", ExternalSubject: "nc-user"},
		LoginName: "nc-login", AppPassword: []byte("test app password is long enough"),
	}
	result, err := publishNextcloudUpload(t.Context(), publisher, credential, target, NextcloudUploadPublishRequest{
		Mode:          NextcloudUploadPublishOrdinary,
		StagingName:   ".carlina-upload-0123456789abcdef0123456789abcdef.jpg",
		StagingSuffix: ".jpg",
		Content:       bytes.NewReader([]byte("image bytes")), Bytes: 11, MediaType: "image/jpeg",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Path != target.FinalPath || publisher.ordinary.ParentPath != target.ParentPath ||
		publisher.ordinary.FinalPath != target.FinalPath ||
		publisher.ordinary.StagingPath != "/Photos/2026/.carlina-upload-0123456789abcdef0123456789abcdef.jpg" {
		t.Fatalf("publication result=%+v request=%+v", result, publisher.ordinary)
	}
	if _, err := publishNextcloudUpload(t.Context(), publisher, credential, target, NextcloudUploadPublishRequest{
		Mode: NextcloudUploadPublishOrdinary, StagingName: "ordinary-name-without-reserved-prefix", StagingSuffix: ".jpg", Content: bytes.NewReader(nil),
		Bytes: 1, MediaType: "image/jpeg",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("unsafe staging name error = %v", err)
	}
	for _, stagingName := range []string{
		".carlina-upload-0123456789abcdef0123456789abcdef",
		".carlina-upload-0123456789abcdef0123456789abcdef.jpeg",
		".carlina-upload-0123456789abcdef0123456789abcdef.jpg.exe",
	} {
		if _, err := publishNextcloudUpload(t.Context(), publisher, credential, target, NextcloudUploadPublishRequest{
			Mode: NextcloudUploadPublishOrdinary, StagingName: stagingName, StagingSuffix: ".jpg", Content: bytes.NewReader([]byte("image bytes")),
			Bytes: 11, MediaType: "image/jpeg",
		}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("staging name %q error = %v, want ErrInvalidInput", stagingName, err)
		}
	}
	if _, err := publishNextcloudUpload(t.Context(), publisher, credential, target, NextcloudUploadPublishRequest{
		Mode: NextcloudUploadPublishOrdinary, StagingName: ".carlina-upload-0123456789abcdef0123456789abcdef.jpeg", StagingSuffix: ".jpeg",
		Content: bytes.NewReader([]byte("image bytes")), Bytes: 11, MediaType: "image/jpeg",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("noncanonical descriptor suffix error = %v, want ErrInvalidInput", err)
	}
}

func TestPublishNextcloudUploadRejectsUnverifiedAdapterOutcome(t *testing.T) {
	t.Parallel()
	target := NextcloudUploadTarget{FinalPath: "/Photos/Lake.jpg"}
	publisher := &uploadPublisherFake{ordinaryResult: nextcloud.DAVUploadResult{
		Path: "/Photos/Lake.jpg", ETag: `W/"weak"`, ContentLength: 1, MediaType: "image/jpeg",
	}}
	credential := identity.ConnectorCredential{Account: identity.ConnectorAccount{ExternalSubject: "nc-user"}, LoginName: "nc-login"}
	_, err := publishNextcloudUpload(t.Context(), publisher, credential, target, NextcloudUploadPublishRequest{
		Mode: NextcloudUploadPublishOrdinary, StagingName: ".carlina-upload-0123456789abcdef0123456789abcdef.jpg", StagingSuffix: ".jpg",
		Content: bytes.NewReader([]byte{1}), Bytes: 1, MediaType: "image/jpeg",
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("weak ETag result = %v", err)
	}
}

func TestPublishNextcloudUploadResumesOrdinaryFinalWithoutReput(t *testing.T) {
	t.Parallel()
	target := NextcloudUploadTarget{ParentPath: "/Photos", FinalPath: "/Photos/Lake.jpg"}
	publisher := &uploadPublisherFake{recoveryResult: nextcloud.DAVUploadResult{
		Path: target.FinalPath, ETag: `"recovered"`, FileID: "file-id", ContentLength: 11, MediaType: "image/jpeg",
	}}
	credential := identity.ConnectorCredential{
		Account: identity.ConnectorAccount{ExternalSubject: "nc-user"}, LoginName: "nc-login",
		AppPassword: []byte("test app password is long enough"),
	}
	result, err := publishNextcloudUpload(t.Context(), publisher, credential, target, NextcloudUploadPublishRequest{
		Mode: NextcloudUploadPublishOrdinary, Resume: true,
		StagingName: ".carlina-upload-0123456789abcdef0123456789abcdef.jpg", StagingSuffix: ".jpg",
		Content: strings.NewReader("image bytes"), Bytes: 11, MediaType: "image/jpeg",
	})
	if err != nil || result.Path != target.FinalPath {
		t.Fatalf("recovered publication = %+v, %v", result, err)
	}
	if publisher.ordinary.Content != nil || publisher.legacyRecovery.FinalPath != target.FinalPath ||
		publisher.legacyRecovery.StagingPath != "/Photos/.carlina-upload-0123456789abcdef0123456789abcdef" ||
		publisher.recovery.StagingPath != "/Photos/.carlina-upload-0123456789abcdef0123456789abcdef.jpg" {
		t.Fatalf("recovery/fresh requests = %+v / %+v", publisher.recovery, publisher.ordinary)
	}
}

func TestPublishNextcloudUploadFencesLegacyOrdinaryIdentityBeforeCurrentStaging(t *testing.T) {
	target := NextcloudUploadTarget{ParentPath: "/Photos", FinalPath: "/Photos/Lake.jpg"}
	credential := identity.ConnectorCredential{
		Account: identity.ConnectorAccount{ExternalSubject: "nc-user"}, LoginName: "nc-login",
		AppPassword: []byte("test app password is long enough"),
	}
	request := NextcloudUploadPublishRequest{
		Mode: NextcloudUploadPublishOrdinary, Resume: true,
		StagingName: ".carlina-upload-0123456789abcdef0123456789abcdef.jpg", StagingSuffix: ".jpg",
		Content: strings.NewReader("image bytes"), Bytes: 11, MediaType: "image/jpeg",
	}
	for _, test := range []struct {
		name        string
		publisher   *uploadPublisherFake
		wantErr     error
		wantUpload  bool
		wantCurrent bool
	}{
		{name: "legacy staging only completes then current final is clean", publisher: &uploadPublisherFake{
			legacyRecoveryResult: nextcloud.DAVUploadResult{
				Path: target.FinalPath, ETag: `"legacy"`, ContentLength: 11, MediaType: "image/jpeg",
			},
			recoveryResult: nextcloud.DAVUploadResult{
				Path: target.FinalPath, ETag: `"current"`, ContentLength: 11, MediaType: "image/jpeg",
			},
		}, wantCurrent: true},
		{name: "both absent allows suffixed publication", publisher: &uploadPublisherFake{}, wantUpload: true, wantCurrent: true},
		{name: "exact final with retained legacy staging remains pending", publisher: &uploadPublisherFake{legacyRecoveryErr: nextcloud.ErrDAVUploadPending}, wantErr: nextcloud.ErrDAVUploadPending},
		{name: "exact final plus retained current staging remains pending", publisher: &uploadPublisherFake{recoveryErr: nextcloud.ErrDAVUploadPending}, wantErr: nextcloud.ErrDAVUploadPending, wantCurrent: true},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			candidate := request
			candidate.Content = strings.NewReader("image bytes")
			result, err := publishNextcloudUpload(t.Context(), test.publisher, credential, target, candidate)
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) || (test.wantCurrent != (test.publisher.recovery.StagingPath != "")) ||
					test.publisher.ordinary.StagingPath != "" {
					t.Fatalf("legacy fence result=%+v err=%v current recovery=%+v upload=%+v", result, err, test.publisher.recovery, test.publisher.ordinary)
				}
				return
			}
			if err != nil || result.Path != target.FinalPath ||
				test.publisher.legacyRecovery.StagingPath != "/Photos/.carlina-upload-0123456789abcdef0123456789abcdef" {
				t.Fatalf("legacy fence result=%+v err=%v legacy=%+v current=%+v upload=%+v", result, err, test.publisher.legacyRecovery, test.publisher.recovery, test.publisher.ordinary)
			}
			if test.wantCurrent && test.publisher.recovery.StagingPath != "/Photos/.carlina-upload-0123456789abcdef0123456789abcdef.jpg" {
				t.Fatalf("current staging recovery = %+v", test.publisher.recovery)
			}
			if test.wantUpload && test.publisher.ordinary.StagingPath != "/Photos/.carlina-upload-0123456789abcdef0123456789abcdef.jpg" {
				t.Fatalf("current staging upload = %+v", test.publisher.ordinary)
			}
			if !test.wantUpload && test.publisher.ordinary.StagingPath != "" {
				t.Fatalf("current recovery unexpectedly uploaded: recovery=%+v upload=%+v", test.publisher.recovery, test.publisher.ordinary)
			}
		})
	}
}

func TestPublishNextcloudUploadSupportsExtensionlessOrdinaryAndChunkedFinals(t *testing.T) {
	target := NextcloudUploadTarget{ParentPath: "/Photos", FinalPath: "/Photos/camera"}
	credential := identity.ConnectorCredential{
		Account: identity.ConnectorAccount{ExternalSubject: "nc-user"}, LoginName: "nc-login",
		AppPassword: []byte("test app password is long enough"),
	}
	t.Run("ordinary uses descriptor suffix", func(t *testing.T) {
		publisher := &uploadPublisherFake{}
		result, err := publishNextcloudUpload(t.Context(), publisher, credential, target, NextcloudUploadPublishRequest{
			Mode: NextcloudUploadPublishOrdinary, StagingName: ".carlina-upload-0123456789abcdef0123456789abcdef.jpg", StagingSuffix: ".jpg",
			Content: strings.NewReader("image bytes"), Bytes: 11, MediaType: "image/jpeg",
		})
		if err != nil || result.Path != target.FinalPath || publisher.ordinary.StagingPath != "/Photos/.carlina-upload-0123456789abcdef0123456789abcdef.jpg" {
			t.Fatalf("extensionless ordinary result=%+v err=%v request=%+v", result, err, publisher.ordinary)
		}
	})
	t.Run("chunked remains extension agnostic", func(t *testing.T) {
		publisher := &uploadPublisherFake{chunkedResult: nextcloud.DAVChunkedUploadResult{
			Path: target.FinalPath, ETag: `"chunked"`, ContentLength: 11, MediaType: "image/jpeg",
		}}
		result, err := publishNextcloudUpload(t.Context(), publisher, credential, target, NextcloudUploadPublishRequest{
			Mode: NextcloudUploadPublishChunkedV2, UploadID: "0123456789abcdef0123456789abcdef", ChunkBytes: 5 << 20,
			Content: strings.NewReader("image bytes"), Bytes: 11, MediaType: "image/jpeg",
		})
		if err != nil || result.Path != target.FinalPath || publisher.chunked.FinalPath != target.FinalPath || publisher.chunked.Resume {
			t.Fatalf("extensionless chunked result=%+v err=%v request=%+v", result, err, publisher.chunked)
		}
	})
}

func TestValidateNextcloudUploadTargetAcceptsRootAndNestedImmediateChildren(t *testing.T) {
	t.Parallel()
	base := NextcloudUploadTarget{
		DestinationID:       nextcloudUploadDestinationPrefix + "00000000-0000-4000-8000-000000000001",
		SourceBindingID:     "00000000-0000-4000-8000-000000000001",
		LibraryID:           "00000000-0000-4000-8000-000000000002",
		AuthorityRevision:   1,
		SelectionPolicyID:   "00000000-0000-4000-8000-000000000003",
		SelectionGeneration: 1,
		SelectionDigest:     "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	for _, test := range []struct {
		name      string
		child     string
		filename  string
		parent    string
		finalPath string
		wantErr   bool
	}{
		{name: "root", child: "/", filename: "Lake.jpg", parent: "/", finalPath: "/Lake.jpg"},
		{name: "nested", child: "/2026", filename: "Lake.jpg", parent: "/Photos/2026", finalPath: "/Photos/2026/Lake.jpg"},
		{name: "nested descendant", child: "/2026", filename: "Lake.jpg", parent: "/Photos/2026", finalPath: "/Photos/2026/nested/Lake.jpg", wantErr: true},
		{name: "wrong root child", child: "/", filename: "Lake.jpg", parent: "/", finalPath: "/nested/Lake.jpg", wantErr: true},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			target := base
			target.RelativeChild, target.Filename, target.ParentPath, target.FinalPath =
				test.child, test.filename, test.parent, test.finalPath
			_, err := validateNextcloudUploadTarget(target)
			if test.wantErr {
				if !errors.Is(err, ErrInvalidInput) {
					t.Fatalf("validateNextcloudUploadTarget() = %v, want ErrInvalidInput", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateNextcloudUploadTarget() = %v", err)
			}
		})
	}
}

func TestCredentialMatchesNextcloudUploadAuthorityPinsUserAndLogin(t *testing.T) {
	t.Parallel()
	authority := nextcloudUploadAuthority{
		connectorID: "00000000-0000-4000-8000-000000000004", canonicalUserID: "owner-user", loginName: "owner-login",
	}
	credential := identity.ConnectorCredential{Account: identity.ConnectorAccount{
		ID: authority.connectorID, Provider: "nextcloud", State: "active", ExternalSubject: authority.canonicalUserID,
	}, LoginName: authority.loginName}
	if !credentialMatchesNextcloudUploadAuthority(credential, authority) {
		t.Fatal("matching credential was rejected")
	}
	for _, mutate := range []func(*identity.ConnectorCredential){
		func(value *identity.ConnectorCredential) { value.Account.ExternalSubject = "different-user" },
		func(value *identity.ConnectorCredential) { value.LoginName = "different-login" },
		func(value *identity.ConnectorCredential) { value.Account.State = "reauthorization_required" },
		func(value *identity.ConnectorCredential) { value.Account.ID = "00000000-0000-4000-8000-000000000005" },
	} {
		candidate := credential
		mutate(&candidate)
		if credentialMatchesNextcloudUploadAuthority(candidate, authority) {
			t.Fatalf("credential mismatch was accepted: %+v", candidate.Account)
		}
	}
}

func TestVerifyPublishedNextcloudUploadPinsAndHashesFinalContent(t *testing.T) {
	t.Parallel()
	content := []byte("verified upload content")
	digest := sha256.Sum256(content)
	expectedSHA256 := hex.EncodeToString(digest[:])
	target := NextcloudUploadTarget{FinalPath: "/Photos/Lake.jpg"}
	credential := identity.ConnectorCredential{Account: identity.ConnectorAccount{ExternalSubject: "owner-user"}, LoginName: "owner-login"}
	published := VerifiedNextcloudUploadObject{
		Path: target.FinalPath, ETag: `"final-v1"`, Bytes: int64(len(content)), MediaType: "image/jpeg",
	}
	for _, test := range []struct {
		name       string
		body       []byte
		readErr    error
		wantErr    error
		wantResult bool
	}{
		{name: "exact", body: content, wantResult: true},
		{name: "hash mismatch", body: []byte("different uploaded data"), wantErr: ErrConflict},
		{name: "changed precondition", readErr: nextcloud.ErrDAVPrecondition, wantErr: ErrChanged},
		{name: "truncated", body: content[:len(content)-1], wantErr: ErrConflict},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			reader := &uploadFinalReaderFake{err: test.readErr}
			if test.readErr == nil {
				body := &uploadTrackingReadCloser{reader: bytes.NewReader(test.body)}
				reader.body = body
				reader.response = nextcloud.DAVFileResponse{
					StatusCode: 200, Body: body, ContentLength: published.Bytes, TotalLength: published.Bytes,
					ETag: published.ETag, MediaType: published.MediaType,
				}
			}
			result, err := verifyPublishedNextcloudUpload(t.Context(), reader, credential, target, published, expectedSHA256)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("verifyPublishedNextcloudUpload() error = %v, want %v", err, test.wantErr)
			}
			if test.wantResult {
				if err != nil || result.Path != published.Path || result.ETag != published.ETag {
					t.Fatalf("verifyPublishedNextcloudUpload() = %+v, %v", result, err)
				}
				if reader.request.Method != "GET" || reader.request.Path != target.FinalPath ||
					reader.request.ExpectedETag != published.ETag || reader.request.ExpectedBytes != published.Bytes {
					t.Fatalf("pinned reread request = %+v", reader.request)
				}
			} else if result != (VerifiedNextcloudUploadObject{}) {
				t.Fatalf("failed verification exposed facts: %+v", result)
			}
			if reader.body != nil && !reader.body.closed {
				t.Fatal("final reread body was not closed")
			}
		})
	}
}

type uploadPublisherFake struct {
	ordinary             nextcloud.DAVUploadRequest
	recovery             nextcloud.DAVUploadRecoveryRequest
	recoveryResult       nextcloud.DAVUploadResult
	recoveryErr          error
	legacyRecovery       nextcloud.DAVLegacyUploadRecoveryRequest
	legacyRecoveryResult nextcloud.DAVUploadResult
	legacyRecoveryErr    error
	ordinaryResult       nextcloud.DAVUploadResult
	chunked              nextcloud.DAVChunkedUploadRequest
	chunkedResult        nextcloud.DAVChunkedUploadResult
}

func (fake *uploadPublisherFake) RecoverDAVUpload(_ context.Context, _, _ string, _ []byte,
	request nextcloud.DAVUploadRecoveryRequest,
) (nextcloud.DAVUploadResult, error) {
	fake.recovery = request
	if fake.recoveryErr != nil || fake.recoveryResult.Path != "" {
		return fake.recoveryResult, fake.recoveryErr
	}
	return nextcloud.DAVUploadResult{}, nextcloud.ErrDAVNotFound
}

func (fake *uploadPublisherFake) RecoverLegacyDAVUpload(_ context.Context, _, _ string, _ []byte,
	request nextcloud.DAVLegacyUploadRecoveryRequest,
) (nextcloud.DAVUploadResult, error) {
	fake.legacyRecovery = request
	if fake.legacyRecoveryErr != nil || fake.legacyRecoveryResult.Path != "" {
		return fake.legacyRecoveryResult, fake.legacyRecoveryErr
	}
	return nextcloud.DAVUploadResult{}, nextcloud.ErrDAVNotFound
}

type uploadFinalReaderFake struct {
	response nextcloud.DAVFileResponse
	err      error
	request  nextcloud.DAVFileRequest
	body     *uploadTrackingReadCloser
}

func (fake *uploadFinalReaderFake) OpenDAVFile(_ context.Context, _, _ string, _ []byte,
	request nextcloud.DAVFileRequest,
) (nextcloud.DAVFileResponse, error) {
	fake.request = request
	return fake.response, fake.err
}

type uploadTrackingReadCloser struct {
	reader io.Reader
	closed bool
}

func (body *uploadTrackingReadCloser) Read(target []byte) (int, error) {
	return body.reader.Read(target)
}
func (body *uploadTrackingReadCloser) Close() error {
	body.closed = true
	return nil
}

func (fake *uploadPublisherFake) UploadDAVFile(_ context.Context, _, _ string, _ []byte,
	request nextcloud.DAVUploadRequest,
) (nextcloud.DAVUploadResult, error) {
	fake.ordinary = request
	if fake.ordinaryResult.Path != "" {
		return fake.ordinaryResult, nil
	}
	if _, err := io.ReadAll(request.Content); err != nil {
		return nextcloud.DAVUploadResult{}, err
	}
	return nextcloud.DAVUploadResult{
		Path: request.FinalPath, ETag: `"verified"`, FileID: "file-id", ContentLength: request.ContentLength,
		MediaType: request.MediaType,
	}, nil
}

func (fake *uploadPublisherFake) UploadDAVFileChunkedV2(_ context.Context, _, _ string, _ []byte,
	request nextcloud.DAVChunkedUploadRequest,
) (nextcloud.DAVChunkedUploadResult, error) {
	fake.chunked = request
	return fake.chunkedResult, nil
}
