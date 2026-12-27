package nextcloud

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testDAVChunkedUploadID = "ac7fc5e8a3fb4a7ca15d74c82e5a82d4"
	testDAVChunkedFinal    = "/Uploads/Łódź/Carlina łąka.jxl"
)

func TestUploadDAVFileChunkedV2PublishesNumericChunksWithVirtualChildrenAndVerifiedFinal(t *testing.T) {
	payload := testDAVChunkedPayload()
	fixture := newDAVChunkedUploadFixture(t, payload)
	defer fixture.server.Close()

	result, err := fixture.client().UploadDAVFileChunkedV2(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), fixture.request(payload))
	if err != nil {
		t.Fatal(err)
	}
	if result.Path != testDAVChunkedFinal || result.ETag != `"chunked-final-v1"` || result.FileID != "chunked-final" ||
		result.ContentLength != int64(len(payload)) || result.MediaType != "image/jxl" {
		t.Fatalf("chunked upload result = %+v", result)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if !fixture.finalExists || fixture.collectionExists || string(fixture.finalBody) != string(payload) {
		t.Fatalf("remote state final=%t collection=%t bytes=%d", fixture.finalExists, fixture.collectionExists, len(fixture.finalBody))
	}
	wantCalls := []string{
		"PROPFIND final",
		"MKCOL collection",
		"PROPFIND collection",
		"PUT 00000001",
		"PUT 00000002",
		"MOVE .file",
		"PROPFIND final",
		"PROPFIND collection",
	}
	if strings.Join(fixture.calls, "\n") != strings.Join(wantCalls, "\n") {
		t.Fatalf("calls =\n%s\nwant=\n%s", strings.Join(fixture.calls, "\n"), strings.Join(wantCalls, "\n"))
	}
}

func TestUploadDAVFileChunkedV2RejectsUnknownCollectionChild(t *testing.T) {
	payload := testDAVChunkedPayload()
	fixture := newDAVChunkedUploadFixture(t, payload)
	fixture.collectionExtras = []string{".unexpected"}
	defer fixture.server.Close()

	_, err := fixture.client().UploadDAVFileChunkedV2(context.Background(), "canonical.user",
		"login@example.test", testDAVUploadPassword(), fixture.request(payload))
	if !errors.Is(err, ErrDAVConflict) {
		t.Fatalf("unknown collection child error=%v", err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if len(fixture.puts) != 0 || fixture.finalExists || !fixture.collectionExists {
		t.Fatalf("unknown child changed remote state: puts=%v final=%t collection=%t",
			fixture.puts, fixture.finalExists, fixture.collectionExists)
	}
}

func TestUploadDAVFileChunkedV2ResumesOnlyMismatchedChunks(t *testing.T) {
	payload := testDAVChunkedPayload()
	fixture := newDAVChunkedUploadFixture(t, payload)
	fixture.collectionExists = true
	fixture.chunks[1] = append([]byte(nil), payload[:davChunkedUploadMinimumChunkBytes]...)
	fixture.chunks[2] = []byte("stale final chunk")
	defer fixture.server.Close()

	result, err := fixture.client().UploadDAVFileChunkedV2(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), fixture.request(payload))
	if err != nil || result.Path != testDAVChunkedFinal {
		t.Fatalf("chunked resume result=%+v err=%v", result, err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if got := fixture.puts; len(got) != 1 || got[0] != 2 {
		t.Fatalf("resume PUT indexes=%v, want [2]", got)
	}
	if !fixture.sawChunkReplace || string(fixture.finalBody) != string(payload) {
		t.Fatalf("resume replacement=%t final bytes=%d", fixture.sawChunkReplace, len(fixture.finalBody))
	}
}

func TestUploadDAVFileChunkedV2RejectsExistingFinalBeforeUploadCollection(t *testing.T) {
	payload := testDAVChunkedPayload()
	fixture := newDAVChunkedUploadFixture(t, payload)
	fixture.finalExists = true
	fixture.finalBody = []byte("sentinel must remain untouched")
	defer fixture.server.Close()

	_, err := fixture.client().UploadDAVFileChunkedV2(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), fixture.request(payload))
	if !errors.Is(err, ErrDAVConflict) {
		t.Fatalf("existing final error=%v", err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if string(fixture.finalBody) != "sentinel must remain untouched" || fixture.collectionExists || len(fixture.calls) != 1 {
		t.Fatalf("sentinel or collection changed: calls=%v collection=%t final=%q", fixture.calls, fixture.collectionExists, fixture.finalBody)
	}
}

func TestUploadDAVFileChunkedV2ResumesExactFinalAfterRestart(t *testing.T) {
	payload := testDAVChunkedPayload()
	fixture := newDAVChunkedUploadFixture(t, payload)
	fixture.finalExists = true
	fixture.finalBody = append([]byte(nil), payload...)
	defer fixture.server.Close()
	request := fixture.request(payload)
	request.Resume = true

	result, err := fixture.client().UploadDAVFileChunkedV2(context.Background(), "canonical.user",
		"login@example.test", testDAVUploadPassword(), request)
	if err != nil || result.Path != testDAVChunkedFinal || result.ContentLength != int64(len(payload)) {
		t.Fatalf("resumed final = %+v, %v", result, err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.collectionExists || len(fixture.puts) != 0 || strings.Join(fixture.calls, "\n") !=
		strings.Join([]string{"PROPFIND final", "PROPFIND final", "PROPFIND collection"}, "\n") {
		t.Fatalf("restart recovery mutated upload: calls=%v puts=%v collection=%t", fixture.calls,
			fixture.puts, fixture.collectionExists)
	}
}

func TestUploadDAVFileChunkedV2ClassifiesAmbiguousFinalMove(t *testing.T) {
	payload := testDAVChunkedPayload()
	for _, test := range []struct {
		name    string
		outcome string
		wantErr error
	}{
		{name: "exact final is success", outcome: "success"},
		{name: "different final is conflict", outcome: "conflict", wantErr: ErrDAVConflict},
		{name: "no final remains pending", outcome: "pending", wantErr: ErrDAVUploadPending},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			fixture := newDAVChunkedUploadFixture(t, payload)
			fixture.moveOutcome = test.outcome
			defer fixture.server.Close()
			result, err := fixture.client().UploadDAVFileChunkedV2(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), fixture.request(payload))
			if test.wantErr == nil {
				if err != nil || result.Path != testDAVChunkedFinal {
					t.Fatalf("ambiguous success result=%+v err=%v", result, err)
				}
			} else if !errors.Is(err, test.wantErr) {
				t.Fatalf("ambiguous %s error=%v", test.outcome, err)
			}
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			if fixture.deletes != 0 {
				t.Fatalf("ambiguous MOVE deleted resumable evidence %d times", fixture.deletes)
			}
		})
	}
}

func TestUploadDAVFileChunkedV2ReconcilesCancelledMoveWithoutDeletingEvidence(t *testing.T) {
	payload := testDAVChunkedPayload()
	for _, test := range []struct {
		name        string
		moveOutcome string
		wantResult  bool
	}{
		{name: "MOVE applied before cancellation", moveOutcome: "cancel-success", wantResult: true},
		{name: "MOVE not applied before cancellation", moveOutcome: "cancel-pending"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			fixture := newDAVChunkedUploadFixture(t, payload)
			fixture.moveOutcome = test.moveOutcome
			defer fixture.server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fixture.moveCancel = cancel

			result, err := fixture.client().UploadDAVFileChunkedV2(ctx, "canonical.user", "login@example.test", testDAVUploadPassword(), fixture.request(payload))
			if test.wantResult {
				if err != nil || result.Path != testDAVChunkedFinal {
					t.Fatalf("cancelled MOVE success result=%+v err=%v", result, err)
				}
			} else if !errors.Is(err, ErrDAVUploadPending) {
				t.Fatalf("cancelled unapplied MOVE error=%v", err)
			}
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			if fixture.deletes != 0 {
				t.Fatalf("cancelled MOVE deleted resumable evidence %d times", fixture.deletes)
			}
		})
	}
}

func TestUploadDAVFileChunkedV2ReturnsPendingWhenSuccessfulMoveLeavesCollection(t *testing.T) {
	payload := testDAVChunkedPayload()
	fixture := newDAVChunkedUploadFixture(t, payload)
	fixture.moveOutcome = "retain-collection"
	defer fixture.server.Close()

	_, err := fixture.client().UploadDAVFileChunkedV2(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), fixture.request(payload))
	if !errors.Is(err, ErrDAVUploadPending) {
		t.Fatalf("MOVE with remaining collection error=%v", err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if !fixture.finalExists || !fixture.collectionExists || fixture.deletes != 0 {
		t.Fatalf("remaining collection state final=%t collection=%t deletes=%d", fixture.finalExists, fixture.collectionExists, fixture.deletes)
	}
}

func TestUploadDAVFileChunkedV2CancelsOnlyExactUploadCollection(t *testing.T) {
	payload := testDAVChunkedPayload()
	fixture := newDAVChunkedUploadFixture(t, payload)
	defer fixture.server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := fixture.request(payload)
	request.Content = &cancellingDAVChunkedReader{cancel: cancel}
	_, err := fixture.client().UploadDAVFileChunkedV2(ctx, "canonical.user", "login@example.test", testDAVUploadPassword(), request)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled upload error=%v", err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.deletes != 1 || fixture.collectionExists || fixture.finalExists {
		t.Fatalf("cancellation state deletes=%d collection=%t final=%t", fixture.deletes, fixture.collectionExists, fixture.finalExists)
	}
}

func TestUploadDAVFileChunkedV2DoesNotAbortForAnAmbiguousReaderError(t *testing.T) {
	payload := testDAVChunkedPayload()
	fixture := newDAVChunkedUploadFixture(t, payload)
	defer fixture.server.Close()
	request := fixture.request(payload)
	request.Content = errDAVChunkedReader{err: context.Canceled}
	_, err := fixture.client().UploadDAVFileChunkedV2(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), request)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ambiguous reader error=%v", err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.deletes != 0 || !fixture.collectionExists {
		t.Fatalf("ambiguous reader changed remote collection: deletes=%d exists=%t", fixture.deletes, fixture.collectionExists)
	}
}

func TestUploadDAVFileChunkedV2PreservesCollectionAfterNetworkFailure(t *testing.T) {
	payload := testDAVChunkedPayload()
	fixture := newDAVChunkedUploadFixture(t, payload)
	fixture.failChunk = 1
	defer fixture.server.Close()
	_, err := fixture.client().UploadDAVFileChunkedV2(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), fixture.request(payload))
	if !errors.Is(err, ErrDAVUnavailable) || strings.Contains(err.Error(), "private remote response body") || strings.Contains(err.Error(), string(testDAVUploadPassword())) {
		t.Fatalf("network failure error=%v", err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.deletes != 0 || !fixture.collectionExists || fixture.finalExists {
		t.Fatalf("network ambiguity state deletes=%d collection=%t final=%t", fixture.deletes, fixture.collectionExists, fixture.finalExists)
	}
}

func TestDAVChunkedUploadValidationRejectsUnsafeInputs(t *testing.T) {
	client, err := newLegacyClient("https://cloud.example.test", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	payload := strings.NewReader("content")
	valid := DAVChunkedUploadRequest{
		UploadID: testDAVChunkedUploadID, FinalPath: testDAVChunkedFinal, Content: payload,
		ContentLength: davChunkedUploadMinimumChunkBytes, MediaType: "image/jxl", ChunkSize: davChunkedUploadMinimumChunkBytes,
	}
	invalid := []DAVChunkedUploadRequest{
		func() DAVChunkedUploadRequest { copy := valid; copy.UploadID = "too-short"; return copy }(),
		func() DAVChunkedUploadRequest {
			copy := valid
			copy.UploadID = strings.Repeat("a", davChunkedUploadIDMinimumBytes-1) + "/"
			return copy
		}(),
		func() DAVChunkedUploadRequest {
			copy := valid
			copy.FinalPath = "/Uploads/Carlina%20escape.jxl"
			return copy
		}(),
		func() DAVChunkedUploadRequest {
			copy := valid
			copy.FinalPath = "/Uploads/.carlina-upload-not-final"
			return copy
		}(),
		func() DAVChunkedUploadRequest {
			copy := valid
			copy.FinalPath = "/.carlina-upload-4fhf7d97ff2e4cb7b4582d75/file.jxl"
			return copy
		}(),
		func() DAVChunkedUploadRequest { copy := valid; copy.ContentLength = 0; return copy }(),
		func() DAVChunkedUploadRequest {
			copy := valid
			copy.ChunkSize = davChunkedUploadMinimumChunkBytes - 1
			return copy
		}(),
		func() DAVChunkedUploadRequest {
			copy := valid
			copy.ChunkSize = davChunkedUploadMaximumChunkBytes + 1
			return copy
		}(),
		func() DAVChunkedUploadRequest {
			copy := valid
			copy.ContentLength = davChunkedUploadMinimumChunkBytes*davChunkedUploadMaximumChunks + 1
			return copy
		}(),
	}
	for index, request := range invalid {
		request.Content = strings.NewReader("content")
		if _, err := client.UploadDAVFileChunkedV2(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), request); !errors.Is(err, ErrInvalidResponse) {
			t.Errorf("invalid request %d error=%v", index, err)
		}
	}
}

func TestUploadDAVFileChunkedV2BoundsResponsesAndDoesNotFollowRedirects(t *testing.T) {
	payload := testDAVChunkedPayload()
	t.Run("oversized exact collection listing", func(t *testing.T) {
		fixture := newDAVChunkedUploadFixture(t, payload)
		fixture.oversizedListing = true
		defer fixture.server.Close()
		_, err := fixture.client().UploadDAVFileChunkedV2(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), fixture.request(payload))
		if !errors.Is(err, ErrInvalidResponse) {
			t.Fatalf("oversized listing error=%v", err)
		}
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		if fixture.deletes != 0 {
			t.Fatalf("oversized response unexpectedly deleted collection")
		}
	})
	t.Run("redirect is not followed", func(t *testing.T) {
		redirected := false
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/nextcloud/redirected" {
				redirected = true
			}
			assertTestAuthentication(t, request)
			http.Redirect(writer, request, "/nextcloud/redirected", http.StatusTemporaryRedirect)
		}))
		defer server.Close()
		request := DAVChunkedUploadRequest{UploadID: testDAVChunkedUploadID, FinalPath: testDAVChunkedFinal,
			Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl", ChunkSize: davChunkedUploadMinimumChunkBytes}
		_, err := testDAVUploadClient(t, server).UploadDAVFileChunkedV2(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), request)
		if !errors.Is(err, ErrDAVUnavailable) || redirected {
			t.Fatalf("redirect error=%v followed=%t", err, redirected)
		}
	})
}

type cancellingDAVChunkedReader struct {
	cancel func()
}

type errDAVChunkedReader struct {
	err error
}

func (reader errDAVChunkedReader) Read([]byte) (int, error) {
	return 0, reader.err
}

func (reader *cancellingDAVChunkedReader) Read([]byte) (int, error) {
	reader.cancel()
	return 0, context.Canceled
}

type davChunkedUploadFixture struct {
	t                *testing.T
	server           *httptest.Server
	mu               sync.Mutex
	collectionExists bool
	finalExists      bool
	finalBody        []byte
	chunks           map[int][]byte
	calls            []string
	puts             []int
	deletes          int
	failChunk        int
	moveOutcome      string
	moveCancel       func()
	oversizedListing bool
	sawChunkReplace  bool
	totalLength      int64
	collectionExtras []string
}

func newDAVChunkedUploadFixture(t *testing.T, payload []byte) *davChunkedUploadFixture {
	fixture := &davChunkedUploadFixture{t: t, chunks: make(map[int][]byte), totalLength: int64(len(payload))}
	fixture.server = httptest.NewServer(http.HandlerFunc(fixture.handle))
	return fixture
}

func (fixture *davChunkedUploadFixture) client() *Client {
	return testDAVUploadClient(fixture.t, fixture.server)
}

func (fixture *davChunkedUploadFixture) request(payload []byte) DAVChunkedUploadRequest {
	return DAVChunkedUploadRequest{
		UploadID: testDAVChunkedUploadID, FinalPath: testDAVChunkedFinal, Content: strings.NewReader(string(payload)),
		ContentLength: int64(len(payload)), MediaType: "image/jxl", SHA256: testDAVUploadSHA256(payload), ChunkSize: davChunkedUploadMinimumChunkBytes,
	}
}

func (fixture *davChunkedUploadFixture) handle(writer http.ResponseWriter, request *http.Request) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	assertTestAuthentication(fixture.t, request)
	finalPath := "/nextcloud/remote.php/dav/files/canonical.user" + testDAVChunkedFinal
	collectionPath := "/nextcloud/remote.php/dav/uploads/canonical.user/" + testDAVChunkedUploadID
	destination := fixture.server.URL + "/nextcloud/remote.php/dav/files/canonical.user/Uploads/%C5%81%C3%B3d%C5%BA/Carlina%20%C5%82%C4%85ka.jxl"
	if request.Header.Get("Destination") != destination || request.Header.Get("OC-Total-Length") != strconvFormatInt(fixture.totalLength) {
		fixture.t.Errorf("%s %s upload headers Destination=%q OC-Total-Length=%q", request.Method, request.URL.Path, request.Header.Get("Destination"), request.Header.Get("OC-Total-Length"))
	}
	switch {
	case request.Method == "PROPFIND" && request.URL.Path == finalPath:
		fixture.calls = append(fixture.calls, "PROPFIND final")
		if !fixture.finalExists {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		writeDAVUploadTestPropfind(writer, request, davUploadTestObject{fileID: "chunked-final", etag: `"chunked-final-v1"`, mediaType: "image/jxl", length: int64(len(fixture.finalBody)), checksum: "sha256:" + testDAVUploadSHA256(fixture.finalBody)})
	case request.Method == "MKCOL" && request.URL.Path == collectionPath:
		fixture.calls = append(fixture.calls, "MKCOL collection")
		if fixture.collectionExists {
			writer.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		fixture.collectionExists = true
		writer.WriteHeader(http.StatusCreated)
	case request.Method == "PROPFIND" && request.URL.Path == collectionPath:
		fixture.calls = append(fixture.calls, "PROPFIND collection")
		if request.Header.Get("Depth") != "1" {
			fixture.t.Errorf("collection Depth=%q", request.Header.Get("Depth"))
		}
		if !fixture.collectionExists {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		if fixture.oversizedListing {
			writer.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(writer, strings.Repeat("x", davChunkedUploadListingBytes+1))
			return
		}
		writeDAVChunkedUploadCollection(writer, request, fixture.chunks, fixture.collectionExtras)
	case request.Method == http.MethodPut && strings.HasPrefix(request.URL.Path, collectionPath+"/"):
		index, err := parseDAVChunkedUploadChunkName(pathBase(request.URL.Path), davChunkedUploadMaximumChunks)
		if err != nil {
			fixture.t.Errorf("chunk path=%q parse=%v", request.URL.Path, err)
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		fixture.calls = append(fixture.calls, "PUT "+pathBase(request.URL.Path))
		if fixture.failChunk == index {
			writer.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(writer, "private remote response body")
			return
		}
		body, err := io.ReadAll(request.Body)
		if err != nil || int64(len(body)) != request.ContentLength || len(request.TransferEncoding) != 0 || request.Header.Get("Content-Type") != "application/octet-stream" {
			fixture.t.Errorf("chunk %d body=%d contentLength=%d transfer=%v type=%q err=%v", index, len(body), request.ContentLength, request.TransferEncoding, request.Header.Get("Content-Type"), err)
		}
		_, exists := fixture.chunks[index]
		if exists {
			fixture.sawChunkReplace = true
		}
		fixture.chunks[index] = append([]byte(nil), body...)
		fixture.puts = append(fixture.puts, index)
		if exists {
			writer.WriteHeader(http.StatusNoContent)
		} else {
			writer.WriteHeader(http.StatusCreated)
		}
	case request.Method == "MOVE" && request.URL.Path == collectionPath+"/.file":
		fixture.calls = append(fixture.calls, "MOVE .file")
		if request.Header.Get("Overwrite") != "F" {
			fixture.t.Errorf("MOVE Overwrite=%q", request.Header.Get("Overwrite"))
		}
		payload, err := fixture.completePayload()
		if err != nil {
			fixture.t.Errorf("invalid uploaded chunks: %v", err)
			writer.WriteHeader(http.StatusConflict)
			return
		}
		switch fixture.moveOutcome {
		case "success":
			fixture.finalExists, fixture.collectionExists, fixture.finalBody = true, false, payload
			panic(http.ErrAbortHandler)
		case "conflict":
			fixture.finalExists, fixture.finalBody = true, []byte("different final")
			panic(http.ErrAbortHandler)
		case "pending":
			panic(http.ErrAbortHandler)
		case "cancel-success":
			fixture.finalExists, fixture.collectionExists, fixture.finalBody = true, false, payload
			fixture.moveCancel()
			panic(http.ErrAbortHandler)
		case "cancel-pending":
			fixture.moveCancel()
			panic(http.ErrAbortHandler)
		case "retain-collection":
			fixture.finalExists, fixture.collectionExists, fixture.finalBody = true, true, payload
			writer.WriteHeader(http.StatusCreated)
		default:
			fixture.finalExists, fixture.collectionExists, fixture.finalBody = true, false, payload
			writer.WriteHeader(http.StatusCreated)
		}
	case request.Method == http.MethodDelete && request.URL.Path == collectionPath:
		fixture.deletes++
		fixture.collectionExists = false
		writer.WriteHeader(http.StatusNoContent)
	default:
		fixture.t.Errorf("unexpected request %s %s", request.Method, request.URL.String())
		writer.WriteHeader(http.StatusNotFound)
	}
}

func (fixture *davChunkedUploadFixture) completePayload() ([]byte, error) {
	keys := make([]int, 0, len(fixture.chunks))
	for index := range fixture.chunks {
		keys = append(keys, index)
	}
	sort.Ints(keys)
	if len(keys) != 2 || keys[0] != 1 || keys[1] != 2 {
		return nil, fmt.Errorf("chunks %v", keys)
	}
	return append(append([]byte(nil), fixture.chunks[1]...), fixture.chunks[2]...), nil
}

func testDAVChunkedPayload() []byte {
	return append(bytes.Repeat([]byte{'a'}, davChunkedUploadMinimumChunkBytes), []byte("final-nextcloud-chunk")...)
}

func writeDAVChunkedUploadCollection(writer http.ResponseWriter, request *http.Request, chunks map[int][]byte,
	extras []string) {
	writer.Header().Set("Content-Type", "application/xml; charset=utf-8")
	writer.WriteHeader(http.StatusMultiStatus)
	_, _ = fmt.Fprintf(writer, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"><d:response><d:href>%s/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`, request.URL.EscapedPath())
	for _, name := range append([]string{davChunkedUploadVirtualFile, davChunkedUploadVirtualTarget}, extras...) {
		_, _ = fmt.Fprintf(writer, `<d:response><d:href>%s/%s</d:href><d:propstat><d:prop><d:resourcetype/><d:getcontentlength>0</d:getcontentlength></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`, request.URL.EscapedPath(), name)
	}
	indexes := make([]int, 0, len(chunks))
	for index := range chunks {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		_, _ = fmt.Fprintf(writer, `<d:response><d:href>%s/%s</d:href><d:propstat><d:prop><d:resourcetype/><d:getcontentlength>%d</d:getcontentlength></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`, request.URL.EscapedPath(), davChunkedUploadChunkName(index), len(chunks[index]))
	}
	_, _ = io.WriteString(writer, `</d:multistatus>`)
}

func pathBase(value string) string {
	parts := strings.Split(value, "/")
	return parts[len(parts)-1]
}

func strconvFormatInt(value int64) string {
	return fmt.Sprintf("%d", value)
}
