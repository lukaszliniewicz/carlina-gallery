package nextcloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testDAVUploadParent        = "/Shared Łódź"
	testDAVUploadFinal         = "/Shared Łódź/Carlina łąka.jxl"
	testDAVUploadStaging       = "/Shared Łódź/.carlina-upload-4fhf7d97ff2e4cb7b4582d75.jxl"
	testDAVUploadStagingSuffix = ".jxl"
	testDAVLegacyUploadStaging = "/Shared Łódź/.carlina-upload-4fhf7d97ff2e4cb7b4582d75"
)

type davUploadTestObject struct {
	collection  bool
	permissions string
	fileID      string
	etag        string
	mediaType   string
	length      int64
	checksum    string
}

func TestUploadDAVFileUsesVerifiedNoOverwriteStagingPublication(t *testing.T) {
	payload := []byte("Carlina upload body\\x00with exact bytes")
	digest := testDAVUploadSHA256(payload)
	var mu sync.Mutex
	var stagingExists, finalExists bool
	var calls []string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, request.Method+" "+request.URL.EscapedPath())
		assertTestAuthentication(t, request)
		switch request.Method {
		case "PROPFIND":
			if request.Header.Get("Depth") != "0" || request.Header.Get("Content-Type") != "application/xml; charset=utf-8" {
				t.Errorf("PROPFIND headers Depth=%q Content-Type=%q", request.Header.Get("Depth"), request.Header.Get("Content-Type"))
			}
			switch request.URL.Path {
			case "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadParent:
				writeDAVUploadTestPropfind(writer, request, davUploadTestObject{collection: true, permissions: "RDNVCK", fileID: "parent"})
			case "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadFinal:
				if !finalExists {
					writer.WriteHeader(http.StatusNotFound)
					return
				}
				writeDAVUploadTestPropfind(writer, request, davUploadTestObject{fileID: "final-id", etag: `"final-v1"`, mediaType: "image/jxl", length: int64(len(payload)), checksum: "SHA256:" + digest})
			case "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadStaging:
				if !stagingExists {
					writer.WriteHeader(http.StatusNotFound)
					return
				}
				writer.Header().Set("X-Hash", "sha256="+digest)
				writeDAVUploadTestPropfind(writer, request, davUploadTestObject{fileID: "staging-id", etag: `"stage-v1"`, mediaType: "image/jxl", length: int64(len(payload))})
			default:
				t.Errorf("unexpected PROPFIND path %q", request.URL.Path)
				writer.WriteHeader(http.StatusNotFound)
			}
		case http.MethodPut:
			if request.URL.Path != "/nextcloud/remote.php/dav/files/canonical.user"+testDAVUploadStaging {
				t.Errorf("PUT path = %q", request.URL.Path)
			}
			if request.Header.Get("If-None-Match") != "" || request.ContentLength != int64(len(payload)) || request.Header.Get("Content-Type") != "image/jxl" ||
				request.Header.Get("Transfer-Encoding") != "" || len(request.TransferEncoding) != 0 {
				t.Errorf("PUT headers If-None-Match=%q ContentLength=%d Content-Type=%q Transfer-Encoding=%q/%v", request.Header.Get("If-None-Match"), request.ContentLength, request.Header.Get("Content-Type"), request.Header.Get("Transfer-Encoding"), request.TransferEncoding)
			}
			body, err := io.ReadAll(request.Body)
			if err != nil || string(body) != string(payload) {
				t.Errorf("PUT body=%q err=%v", body, err)
			}
			stagingExists = true
			writer.WriteHeader(http.StatusCreated)
		case "MOVE":
			if request.URL.Path != "/nextcloud/remote.php/dav/files/canonical.user"+testDAVUploadStaging {
				t.Errorf("MOVE source path = %q", request.URL.Path)
			}
			wantDestination := server.URL + "/nextcloud/remote.php/dav/files/canonical.user/Shared%20%C5%81%C3%B3d%C5%BA/Carlina%20%C5%82%C4%85ka.jxl"
			if request.Header.Get("Destination") != wantDestination || request.Header.Get("Overwrite") != "F" || request.Header.Get("If-None-Match") != "" {
				t.Errorf("MOVE Destination=%q Overwrite=%q If-None-Match=%q", request.Header.Get("Destination"), request.Header.Get("Overwrite"), request.Header.Get("If-None-Match"))
			}
			stagingExists = false
			finalExists = true
			writer.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected request %s %s", request.Method, request.URL.String())
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := testDAVUploadClient(t, server)
	result, err := client.UploadDAVFile(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), DAVUploadRequest{
		ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: testDAVUploadStaging, StagingSuffix: testDAVUploadStagingSuffix,
		Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl", SHA256: digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Path != testDAVUploadFinal || result.ETag != `"final-v1"` || result.FileID != "final-id" ||
		result.ContentLength != int64(len(payload)) || result.MediaType != "image/jxl" {
		t.Fatalf("upload result = %+v", result)
	}
	wantCalls := []string{
		"PROPFIND /nextcloud/remote.php/dav/files/canonical.user/Shared%20%C5%81%C3%B3d%C5%BA",
		"PROPFIND /nextcloud/remote.php/dav/files/canonical.user/Shared%20%C5%81%C3%B3d%C5%BA/Carlina%20%C5%82%C4%85ka.jxl",
		"PROPFIND /nextcloud/remote.php/dav/files/canonical.user/Shared%20%C5%81%C3%B3d%C5%BA/.carlina-upload-4fhf7d97ff2e4cb7b4582d75.jxl",
		"PUT /nextcloud/remote.php/dav/files/canonical.user/Shared%20%C5%81%C3%B3d%C5%BA/.carlina-upload-4fhf7d97ff2e4cb7b4582d75.jxl",
		"PROPFIND /nextcloud/remote.php/dav/files/canonical.user/Shared%20%C5%81%C3%B3d%C5%BA/.carlina-upload-4fhf7d97ff2e4cb7b4582d75.jxl",
		"MOVE /nextcloud/remote.php/dav/files/canonical.user/Shared%20%C5%81%C3%B3d%C5%BA/.carlina-upload-4fhf7d97ff2e4cb7b4582d75.jxl",
		"PROPFIND /nextcloud/remote.php/dav/files/canonical.user/Shared%20%C5%81%C3%B3d%C5%BA/Carlina%20%C5%82%C4%85ka.jxl",
		"PROPFIND /nextcloud/remote.php/dav/files/canonical.user/Shared%20%C5%81%C3%B3d%C5%BA/.carlina-upload-4fhf7d97ff2e4cb7b4582d75.jxl",
	}
	if strings.Join(calls, "\n") != strings.Join(wantCalls, "\n") {
		t.Fatalf("request sequence =\n%s\nwant=\n%s", strings.Join(calls, "\n"), strings.Join(wantCalls, "\n"))
	}
}

func TestUploadDAVFileVerifiesMIMEFromStagingFilename(t *testing.T) {
	for _, test := range []struct {
		name          string
		finalPath     string
		mediaType     string
		stagingSuffix string
	}{
		{name: "PNG", finalPath: "/Shared Łódź/flower.png", mediaType: "image/png", stagingSuffix: ".png"},
		{name: "JPEG", finalPath: "/Shared Łódź/flower.JPG", mediaType: "image/jpeg", stagingSuffix: ".jpg"},
		{name: "extensionless JPEG", finalPath: "/Shared Łódź/flower", mediaType: "image/jpeg", stagingSuffix: ".jpg"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			payload := []byte("MIME from staging filename")
			stagingName, err := DAVUploadStagingName(test.finalPath, "4fhf7d97ff2e4cb7b4582d75", test.stagingSuffix)
			if err != nil {
				t.Fatal(err)
			}
			stagingPath := path.Dir(test.finalPath) + "/" + stagingName
			var stagingExists, finalExists bool
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				assertTestAuthentication(t, request)
				switch {
				case request.Method == "PROPFIND" && request.URL.Path == "/nextcloud/remote.php/dav/files/canonical.user"+testDAVUploadParent:
					writeDAVUploadTestPropfind(writer, request, davUploadTestObject{collection: true, permissions: "RDNVCK"})
				case request.Method == "PROPFIND" && request.URL.Path == "/nextcloud/remote.php/dav/files/canonical.user"+test.finalPath:
					if !finalExists {
						writer.WriteHeader(http.StatusNotFound)
						return
					}
					writeDAVUploadTestPropfind(writer, request, davUploadTestObject{fileID: "final", etag: `"final-v1"`, mediaType: test.mediaType, length: int64(len(payload))})
				case request.Method == "PROPFIND" && request.URL.Path == "/nextcloud/remote.php/dav/files/canonical.user"+stagingPath:
					if !stagingExists {
						writer.WriteHeader(http.StatusNotFound)
						return
					}
					derived, _, err := mime.ParseMediaType(mime.TypeByExtension(path.Ext(request.URL.Path)))
					if err != nil || derived != test.mediaType {
						t.Errorf("staging MIME from %q = %q, %v; want %q", request.URL.Path, derived, err, test.mediaType)
					}
					writeDAVUploadTestPropfind(writer, request, davUploadTestObject{fileID: "staging", etag: `"staging-v1"`, mediaType: derived, length: int64(len(payload))})
				case request.Method == http.MethodPut && request.URL.Path == "/nextcloud/remote.php/dav/files/canonical.user"+stagingPath:
					stagingExists = true
					writer.WriteHeader(http.StatusCreated)
				case request.Method == "MOVE" && request.URL.Path == "/nextcloud/remote.php/dav/files/canonical.user"+stagingPath:
					if request.Header.Get("Overwrite") != "F" {
						t.Errorf("MOVE Overwrite = %q, want F", request.Header.Get("Overwrite"))
					}
					stagingExists, finalExists = false, true
					writer.WriteHeader(http.StatusCreated)
				default:
					t.Errorf("unexpected request %s %s", request.Method, request.URL.Path)
					writer.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			result, err := testDAVUploadClient(t, server).UploadDAVFile(t.Context(), "canonical.user", "login@example.test", testDAVUploadPassword(), DAVUploadRequest{
				ParentPath: testDAVUploadParent, FinalPath: test.finalPath, StagingPath: stagingPath, StagingSuffix: test.stagingSuffix,
				Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: test.mediaType,
			})
			if err != nil || result.Path != test.finalPath || result.MediaType != test.mediaType {
				t.Fatalf("UploadDAVFile() = %+v, %v", result, err)
			}
		})
	}
}

func TestUploadDAVFileRejectsExistingFinalWithoutWriting(t *testing.T) {
	payload := []byte("new upload")
	var putOrMove bool
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assertTestAuthentication(t, request)
		switch request.Method {
		case "PROPFIND":
			switch request.URL.Path {
			case "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadParent:
				writeDAVUploadTestPropfind(writer, request, davUploadTestObject{collection: true, permissions: "RDNVCK"})
			case "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadFinal:
				// The pre-existing sentinel is deliberately a different payload. The
				// adapter returns before staging PUT and never sends MOVE.
				writeDAVUploadTestPropfind(writer, request, davUploadTestObject{fileID: "sentinel", etag: `"sentinel-v1"`, mediaType: "image/jxl", length: 123})
			default:
				writer.WriteHeader(http.StatusNotFound)
			}
		case http.MethodPut, "MOVE":
			putOrMove = true
			writer.WriteHeader(http.StatusInternalServerError)
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	_, err := testDAVUploadClient(t, server).UploadDAVFile(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), DAVUploadRequest{
		ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: testDAVUploadStaging, StagingSuffix: testDAVUploadStagingSuffix,
		Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl", SHA256: testDAVUploadSHA256(payload),
	})
	if !errors.Is(err, ErrDAVConflict) || putOrMove {
		t.Fatalf("UploadDAVFile() error=%v putOrMove=%t", err, putOrMove)
	}
	var classified *DAVUploadError
	stage, family := DAVUploadStage(""), DAVUploadConflictFamily("")
	if errors.As(err, &classified) {
		stage, family = classified.Stage(), classified.Family()
	}
	if !errors.Is(err, ErrDAVConflict) || classified == nil || stage != DAVUploadStageFinalPreflight || family != DAVUploadConflictFamilyConflict {
		t.Fatalf("UploadDAVFile() classification = stage %q family %q, want final_preflight/conflict", stage, family)
	}
}

func TestUploadDAVFileRequiresWritableCollectionParent(t *testing.T) {
	payload := []byte("parent permission payload")
	for _, test := range []struct {
		name   string
		parent davUploadTestObject
	}{
		{name: "not a collection", parent: davUploadTestObject{permissions: "RDNVCK"}},
		{name: "no create child permission", parent: davUploadTestObject{collection: true, permissions: "RDNVK"}},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				calls++
				assertTestAuthentication(t, request)
				if request.Method != "PROPFIND" || request.URL.Path != "/nextcloud/remote.php/dav/files/canonical.user"+testDAVUploadParent || request.Header.Get("Depth") != "0" {
					t.Errorf("unexpected parent proof request %s %s depth=%q", request.Method, request.URL.Path, request.Header.Get("Depth"))
					writer.WriteHeader(http.StatusNotFound)
					return
				}
				writeDAVUploadTestPropfind(writer, request, test.parent)
			}))
			defer server.Close()
			_, err := testDAVUploadClient(t, server).UploadDAVFile(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), DAVUploadRequest{
				ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: testDAVUploadStaging, StagingSuffix: testDAVUploadStagingSuffix,
				Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl",
			})
			var classified *DAVUploadError
			stage := DAVUploadStage("")
			if errors.As(err, &classified) {
				stage = classified.Stage()
			}
			if !errors.Is(err, ErrDAVForbidden) || classified == nil || stage != DAVUploadStageParentProbe || calls != 1 {
				t.Fatalf("UploadDAVFile() error=%v calls=%d", err, calls)
			}
		})
	}
}

func TestUploadDAVFileDoesNotOverwriteSentinelWhenMoveConflicts(t *testing.T) {
	payload := []byte("racing destination payload")
	var mu sync.Mutex
	stagingExists, sentinelFinal := false, false
	var deleteCalls int
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		assertTestAuthentication(t, request)
		switch request.Method {
		case "PROPFIND":
			switch request.URL.Path {
			case "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadParent:
				writeDAVUploadTestPropfind(writer, request, davUploadTestObject{collection: true, permissions: "RDNVCK"})
			case "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadFinal:
				if !sentinelFinal {
					writer.WriteHeader(http.StatusNotFound)
					return
				}
				writeDAVUploadTestPropfind(writer, request, davUploadTestObject{fileID: "sentinel", etag: `"sentinel-v1"`, mediaType: "image/jxl", length: 999})
			case "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadStaging:
				if !stagingExists {
					writer.WriteHeader(http.StatusNotFound)
					return
				}
				writeDAVUploadTestPropfind(writer, request, davUploadTestObject{fileID: "staging", etag: `"stage-v1"`, mediaType: "image/jxl", length: int64(len(payload))})
			default:
				writer.WriteHeader(http.StatusNotFound)
			}
		case http.MethodPut:
			stagingExists = true
			writer.WriteHeader(http.StatusCreated)
		case "MOVE":
			if request.Header.Get("Overwrite") != "F" {
				t.Errorf("MOVE overwrite=%q", request.Header.Get("Overwrite"))
			}
			sentinelFinal = true
			writer.WriteHeader(http.StatusPreconditionFailed)
		case http.MethodDelete:
			if request.URL.Path != "/nextcloud/remote.php/dav/files/canonical.user"+testDAVUploadStaging {
				t.Errorf("cleanup target = %q", request.URL.Path)
			}
			deleteCalls++
			stagingExists = false
			writer.WriteHeader(http.StatusNoContent)
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	_, err := testDAVUploadClient(t, server).UploadDAVFile(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), DAVUploadRequest{
		ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: testDAVUploadStaging, StagingSuffix: testDAVUploadStagingSuffix,
		Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl",
	})
	var classified *DAVUploadError
	stage := DAVUploadStage("")
	if errors.As(err, &classified) {
		stage = classified.Stage()
	}
	if !errors.Is(err, ErrDAVConflict) || classified == nil || stage != DAVUploadStagePublishMove || !sentinelFinal || deleteCalls != 1 {
		t.Fatalf("UploadDAVFile() error=%v sentinelFinal=%t cleanup=%d", err, sentinelFinal, deleteCalls)
	}
}

func TestUploadDAVFileClassifiesAmbiguousMoveOutcomes(t *testing.T) {
	payload := []byte("ambiguous move payload")
	digest := testDAVUploadSHA256(payload)
	for _, test := range []struct {
		name        string
		outcome     string
		wantErr     error
		wantStage   DAVUploadStage
		wantCleanup int
	}{
		{name: "verified success", outcome: "success"},
		{name: "different final is conflict", outcome: "conflict", wantErr: ErrDAVConflict, wantStage: DAVUploadStagePostMoveFinalVerify, wantCleanup: 1},
		{name: "missing final is pending", outcome: "pending", wantErr: ErrDAVUploadPending, wantStage: DAVUploadStagePostMoveStagingVerify, wantCleanup: 0},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			stagingExists, finalExists := false, false
			finalObject := davUploadTestObject{fileID: "final-id", etag: `"final-v1"`, mediaType: "image/jxl", length: int64(len(payload)), checksum: "SHA256:" + digest}
			cleanupCalls := 0
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				assertTestAuthentication(t, request)
				switch request.Method {
				case "PROPFIND":
					switch request.URL.Path {
					case "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadParent:
						writeDAVUploadTestPropfind(writer, request, davUploadTestObject{collection: true, permissions: "RDNVCK"})
					case "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadFinal:
						if !finalExists {
							writer.WriteHeader(http.StatusNotFound)
							return
						}
						writeDAVUploadTestPropfind(writer, request, finalObject)
					case "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadStaging:
						if !stagingExists {
							writer.WriteHeader(http.StatusNotFound)
							return
						}
						writeDAVUploadTestPropfind(writer, request, davUploadTestObject{fileID: "staging-id", etag: `"staging-v1"`, mediaType: "image/jxl", length: int64(len(payload)), checksum: "SHA256:" + digest})
					default:
						writer.WriteHeader(http.StatusNotFound)
					}
				case http.MethodPut:
					stagingExists = true
					writer.WriteHeader(http.StatusCreated)
				case "MOVE":
					switch test.outcome {
					case "success":
						stagingExists, finalExists = false, true
					case "conflict":
						stagingExists, finalExists = true, true
						finalObject.length++
					case "pending":
						stagingExists, finalExists = true, false
					}
					panic(http.ErrAbortHandler)
				case http.MethodDelete:
					if request.URL.Path != "/nextcloud/remote.php/dav/files/canonical.user"+testDAVUploadStaging {
						t.Errorf("cleanup target = %q", request.URL.Path)
					}
					cleanupCalls++
					stagingExists = false
					writer.WriteHeader(http.StatusNoContent)
				default:
					writer.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			result, err := testDAVUploadClient(t, server).UploadDAVFile(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), DAVUploadRequest{
				ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: testDAVUploadStaging, StagingSuffix: testDAVUploadStagingSuffix,
				Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl", SHA256: digest,
			})
			if test.wantErr == nil {
				if err != nil || result.Path != testDAVUploadFinal || cleanupCalls != 0 {
					t.Fatalf("UploadDAVFile() result=%+v err=%v cleanup=%d", result, err, cleanupCalls)
				}
				return
			}
			var classified *DAVUploadError
			stage := DAVUploadStage("")
			if errors.As(err, &classified) {
				stage = classified.Stage()
			}
			if !errors.Is(err, test.wantErr) || classified == nil || stage != test.wantStage || cleanupCalls != test.wantCleanup {
				t.Fatalf("UploadDAVFile() error=%v cleanup=%d", err, cleanupCalls)
			}
		})
	}
}

func TestRecoverDAVUploadReconcilesOnlyKnownFinalAndStaging(t *testing.T) {
	payload := []byte("recovery upload payload")
	digest := testDAVUploadSHA256(payload)
	for _, test := range []struct {
		name        string
		initial     string
		moveOutcome string
		wantErr     error
		wantMove    int
	}{
		{name: "after PUT finishes known staging", initial: "staging", wantMove: 1},
		{name: "after MOVE returns exact final", initial: "final"},
		{name: "exact final with remaining staging is pending", initial: "both", wantErr: ErrDAVUploadPending},
		{name: "both objects absent is fresh upload", initial: "absent", wantErr: ErrDAVNotFound},
		{name: "mismatched final is conflict", initial: "bad-final", wantErr: ErrDAVConflict},
		{name: "mismatched staging is conflict", initial: "bad-staging", wantErr: ErrDAVConflict},
		{name: "ambiguous applied MOVE recovers exact final", initial: "staging", moveOutcome: "applied", wantMove: 1},
		{name: "ambiguous unapplied MOVE remains pending", initial: "staging", moveOutcome: "pending", wantErr: ErrDAVUploadPending, wantMove: 1},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			var stateMu sync.Mutex
			stagingExists := test.initial == "staging" || test.initial == "both"
			finalExists := test.initial == "final" || test.initial == "both"
			finalObject := davUploadTestObject{fileID: "recovered-final", etag: `"recovered-v1"`, mediaType: "image/jxl", length: int64(len(payload)), checksum: "sha256:" + digest}
			stagingObject := davUploadTestObject{fileID: "known-staging", etag: `"stage-v1"`, mediaType: "image/jxl", length: int64(len(payload)), checksum: "sha256:" + digest}
			if test.initial == "bad-final" {
				finalExists = true
				finalObject.length++
			}
			if test.initial == "bad-staging" {
				stagingExists = true
				stagingObject.length++
			}
			moves, deletes := 0, 0
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				assertTestAuthentication(t, request)
				switch {
				case request.Method == "PROPFIND" && request.URL.Path == "/nextcloud/remote.php/dav/files/canonical.user"+testDAVUploadFinal:
					if request.Header.Get("Depth") != "0" {
						t.Errorf("final recovery Depth=%q", request.Header.Get("Depth"))
					}
					stateMu.Lock()
					exists := finalExists
					object := finalObject
					stateMu.Unlock()
					if !exists {
						writer.WriteHeader(http.StatusNotFound)
						return
					}
					writeDAVUploadTestPropfind(writer, request, object)
				case request.Method == "PROPFIND" && request.URL.Path == "/nextcloud/remote.php/dav/files/canonical.user"+testDAVUploadStaging:
					if request.Header.Get("Depth") != "0" {
						t.Errorf("staging recovery Depth=%q", request.Header.Get("Depth"))
					}
					stateMu.Lock()
					exists := stagingExists
					object := stagingObject
					stateMu.Unlock()
					if !exists {
						writer.WriteHeader(http.StatusNotFound)
						return
					}
					writeDAVUploadTestPropfind(writer, request, object)
				case request.Method == "MOVE" && request.URL.Path == "/nextcloud/remote.php/dav/files/canonical.user"+testDAVUploadStaging:
					stateMu.Lock()
					moves++
					stateMu.Unlock()
					wantDestination := server.URL + "/nextcloud/remote.php/dav/files/canonical.user/Shared%20%C5%81%C3%B3d%C5%BA/Carlina%20%C5%82%C4%85ka.jxl"
					if request.Header.Get("Destination") != wantDestination || request.Header.Get("Overwrite") != "F" {
						t.Errorf("recovery MOVE Destination=%q Overwrite=%q", request.Header.Get("Destination"), request.Header.Get("Overwrite"))
					}
					switch test.moveOutcome {
					case "applied":
						stateMu.Lock()
						stagingExists, finalExists = false, true
						stateMu.Unlock()
						panic(http.ErrAbortHandler)
					case "pending":
						panic(http.ErrAbortHandler)
					default:
						stateMu.Lock()
						stagingExists, finalExists = false, true
						stateMu.Unlock()
						writer.WriteHeader(http.StatusCreated)
					}
				case request.Method == http.MethodDelete:
					stateMu.Lock()
					deletes++
					stateMu.Unlock()
					writer.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected recovery request %s %s", request.Method, request.URL.String())
					writer.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			result, err := testDAVUploadClient(t, server).RecoverDAVUpload(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), DAVUploadRecoveryRequest{
				ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: testDAVUploadStaging, StagingSuffix: testDAVUploadStagingSuffix,
				ContentLength: int64(len(payload)), MediaType: "image/jxl", SHA256: digest,
			})
			if test.wantErr == nil {
				if err != nil || result.Path != testDAVUploadFinal || result.FileID != "recovered-final" {
					t.Fatalf("recovery result=%+v err=%v", result, err)
				}
			} else if !errors.Is(err, test.wantErr) {
				t.Fatalf("recovery error=%v want=%v", err, test.wantErr)
			}
			stateMu.Lock()
			gotMoves, gotDeletes := moves, deletes
			stateMu.Unlock()
			if gotMoves != test.wantMove || gotDeletes != 0 {
				t.Fatalf("recovery MOVE=%d DELETE=%d, want MOVE=%d DELETE=0", gotMoves, gotDeletes, test.wantMove)
			}
		})
	}
}

func TestRecoverLegacyDAVUploadFencesUnsuffixedStagingIdentity(t *testing.T) {
	payload := []byte("legacy recovery upload payload")
	digest := testDAVUploadSHA256(payload)
	for _, test := range []struct {
		name          string
		finalExists   bool
		stagingExists bool
		wantErr       error
		wantMove      int
	}{
		{name: "legacy staging only completes", stagingExists: true, wantMove: 1},
		{name: "both absent permits current identity", wantErr: ErrDAVNotFound},
		{name: "exact final plus legacy staging remains pending", finalExists: true, stagingExists: true, wantErr: ErrDAVUploadPending},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			finalExists, stagingExists := test.finalExists, test.stagingExists
			moves := 0
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				assertTestAuthentication(t, request)
				switch {
				case request.Method == "PROPFIND" && request.URL.Path == "/nextcloud/remote.php/dav/files/canonical.user"+testDAVUploadFinal:
					if !finalExists {
						writer.WriteHeader(http.StatusNotFound)
						return
					}
					writeDAVUploadTestPropfind(writer, request, davUploadTestObject{fileID: "legacy-final", etag: `"legacy-final-v1"`, mediaType: "image/jxl", length: int64(len(payload)), checksum: "sha256:" + digest})
				case request.Method == "PROPFIND" && request.URL.Path == "/nextcloud/remote.php/dav/files/canonical.user"+testDAVLegacyUploadStaging:
					if !stagingExists {
						writer.WriteHeader(http.StatusNotFound)
						return
					}
					// Nextcloud can derive this extensionless legacy name as octet-stream.
					writeDAVUploadTestPropfind(writer, request, davUploadTestObject{fileID: "legacy-staging", etag: `"legacy-staging-v1"`, mediaType: "application/octet-stream", length: int64(len(payload)), checksum: "sha256:" + digest})
				case request.Method == "MOVE" && request.URL.Path == "/nextcloud/remote.php/dav/files/canonical.user"+testDAVLegacyUploadStaging:
					if request.Header.Get("Overwrite") != "F" {
						t.Errorf("legacy MOVE Overwrite = %q, want F", request.Header.Get("Overwrite"))
					}
					moves++
					stagingExists, finalExists = false, true
					writer.WriteHeader(http.StatusCreated)
				default:
					t.Errorf("unexpected legacy recovery request %s %s", request.Method, request.URL.Path)
					writer.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			result, err := testDAVUploadClient(t, server).RecoverLegacyDAVUpload(t.Context(), "canonical.user", "login@example.test", testDAVUploadPassword(), DAVLegacyUploadRecoveryRequest{
				ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: testDAVLegacyUploadStaging,
				ContentLength: int64(len(payload)), MediaType: "image/jxl", SHA256: digest,
			})
			if test.wantErr == nil {
				if err != nil || result.Path != testDAVUploadFinal || result.MediaType != "image/jxl" {
					t.Fatalf("RecoverLegacyDAVUpload() = %+v, %v", result, err)
				}
			} else if !errors.Is(err, test.wantErr) {
				t.Fatalf("RecoverLegacyDAVUpload() error = %v, want %v", err, test.wantErr)
			}
			if moves != test.wantMove {
				t.Fatalf("legacy MOVE calls = %d, want %d", moves, test.wantMove)
			}
		})
	}
}

func TestUploadDAVFileCleansOnlyKnownStagingOnFailureAndCancellation(t *testing.T) {
	payload := []byte("cleanup payload")
	for _, test := range []struct {
		name    string
		cancel  bool
		wantErr error
	}{
		{name: "remote failure", wantErr: ErrDAVForbidden},
		{name: "caller cancellation", cancel: true, wantErr: context.Canceled},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			stagingExists := false
			cleanupCalls := 0
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				assertTestAuthentication(t, request)
				switch request.Method {
				case "PROPFIND":
					switch request.URL.Path {
					case "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadParent:
						writeDAVUploadTestPropfind(writer, request, davUploadTestObject{collection: true, permissions: "RDNVCK"})
					case "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadFinal, "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadStaging:
						if stagingExists && request.URL.Path == "/nextcloud/remote.php/dav/files/canonical.user"+testDAVUploadStaging {
							writeDAVUploadTestPropfind(writer, request, davUploadTestObject{mediaType: "image/jxl", length: int64(len(payload))})
							return
						}
						writer.WriteHeader(http.StatusNotFound)
					default:
						writer.WriteHeader(http.StatusNotFound)
					}
				case http.MethodPut:
					stagingExists = true
					writer.WriteHeader(http.StatusCreated)
				case "MOVE":
					writer.WriteHeader(http.StatusForbidden)
				case http.MethodDelete:
					if request.URL.Path != "/nextcloud/remote.php/dav/files/canonical.user"+testDAVUploadStaging {
						t.Errorf("cleanup touched non-staging path %q", request.URL.Path)
					}
					cleanupCalls++
					stagingExists = false
					writer.WriteHeader(http.StatusNoContent)
				default:
					writer.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var content io.Reader = strings.NewReader(string(payload))
			if test.cancel {
				content = &cancellingDAVUploadReader{cancel: cancel}
			}
			_, err := testDAVUploadClient(t, server).UploadDAVFile(ctx, "canonical.user", "login@example.test", testDAVUploadPassword(), DAVUploadRequest{
				ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: testDAVUploadStaging, StagingSuffix: testDAVUploadStagingSuffix,
				Content: content, ContentLength: int64(len(payload)), MediaType: "image/jxl", SHA256: testDAVUploadSHA256(payload),
			})
			if !errors.Is(err, test.wantErr) || cleanupCalls != 1 {
				t.Fatalf("UploadDAVFile() error=%v cleanup=%d", err, cleanupCalls)
			}
		})
	}
}

func TestDAVUploadCleanupAmbiguityRemainsTyped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assertTestAuthentication(t, request)
		if request.Method != http.MethodDelete || request.URL.Path != "/nextcloud/remote.php/dav/files/canonical.user"+testDAVUploadStaging {
			t.Errorf("cleanup request = %s %s", request.Method, request.URL.Path)
		}
		writer.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(writer, "untrusted remote detail")
	}))
	defer server.Close()
	err := testDAVUploadClient(t, server).finishDAVUploadFailure("canonical.user", "login@example.test", testDAVUploadPassword(), testDAVUploadStaging, true, ErrDAVForbidden)
	if !errors.Is(err, ErrDAVForbidden) || !errors.Is(err, ErrDAVCleanupAmbiguous) || strings.Contains(err.Error(), "untrusted remote detail") {
		t.Fatalf("cleanup failure error=%v", err)
	}
}

type cancellingDAVUploadReader struct {
	cancel func()
}

func (reader *cancellingDAVUploadReader) Read([]byte) (int, error) {
	reader.cancel()
	return 0, context.Canceled
}

func TestUploadDAVFileBoundsResponsesAndDoesNotExposeSecrets(t *testing.T) {
	payload := []byte("bounded payload")
	t.Run("oversized propfind", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Method != "PROPFIND" {
				t.Errorf("unexpected method %s", request.Method)
			}
			writer.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(writer, strings.Repeat("x", maxDAVResponseBytes+1))
		}))
		defer server.Close()
		_, err := testDAVUploadClient(t, server).UploadDAVFile(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), DAVUploadRequest{
			ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: testDAVUploadStaging, StagingSuffix: testDAVUploadStagingSuffix,
			Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl",
		})
		if !errors.Is(err, ErrInvalidResponse) {
			t.Fatalf("oversized PROPFIND error=%v", err)
		}
	})

	t.Run("remote error body remains private", func(t *testing.T) {
		const remoteSecret = "do-not-return-this-response-body"
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			assertTestAuthentication(t, request)
			switch request.Method {
			case "PROPFIND":
				switch request.URL.Path {
				case "/nextcloud/remote.php/dav/files/canonical.user" + testDAVUploadParent:
					writeDAVUploadTestPropfind(writer, request, davUploadTestObject{collection: true, permissions: "RDNVCK"})
				default:
					writer.WriteHeader(http.StatusNotFound)
				}
			case http.MethodPut:
				writer.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(writer, remoteSecret)
			case http.MethodDelete:
				writer.WriteHeader(http.StatusNotFound)
			default:
				writer.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()
		_, err := testDAVUploadClient(t, server).UploadDAVFile(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), DAVUploadRequest{
			ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: testDAVUploadStaging, StagingSuffix: testDAVUploadStagingSuffix,
			Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl",
		})
		if !errors.Is(err, ErrDAVUnavailable) || strings.Contains(err.Error(), remoteSecret) || strings.Contains(err.Error(), string(testDAVUploadPassword())) {
			t.Fatalf("unsafe remote error = %v", err)
		}
	})
}

func TestUploadDAVFileDoesNotFollowDAVRedirects(t *testing.T) {
	payload := []byte("redirect guarded payload")
	redirected := false
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/nextcloud/redirected" {
			redirected = true
		}
		assertTestAuthentication(t, request)
		http.Redirect(writer, request, "/nextcloud/redirected", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	_, err := testDAVUploadClient(t, server).UploadDAVFile(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), DAVUploadRequest{
		ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: testDAVUploadStaging, StagingSuffix: testDAVUploadStagingSuffix,
		Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl",
	})
	if !errors.Is(err, ErrDAVUnavailable) || redirected {
		t.Fatalf("UploadDAVFile() error=%v redirected=%t", err, redirected)
	}
}

func TestDAVUploadHTTPClientUsesOnlyCallerContextForWholeUploadDeadline(t *testing.T) {
	client, err := newLegacyClient("https://cloud.example.test", 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	uploadClient := client.davUploadHTTPClient()
	if uploadClient.Timeout != 0 {
		t.Fatalf("upload HTTP timeout = %s, want caller-context-only deadline", uploadClient.Timeout)
	}
	if client.httpClient.Timeout != 15*time.Second {
		t.Fatalf("metadata HTTP timeout changed to %s", client.httpClient.Timeout)
	}
}

func TestDAVUploadInputRejectsEscapesAndUnsafeStaging(t *testing.T) {
	payload := []byte("input validation")
	client, err := newLegacyClient("https://cloud.example.test", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []DAVUploadRequest{
		{ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: "/Shared Łódź/.carlina-upload-short", StagingSuffix: testDAVUploadStagingSuffix, Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl"},
		{ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: "/Shared Łódź/.carlina-upload-4fhf7d97ff2e4cb7b4582d75", StagingSuffix: testDAVUploadStagingSuffix, Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl"},
		{ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: "/Shared Łódź/.carlina-upload-4fhf7d97ff2e4cb7b4582d75.jxl.exe", StagingSuffix: testDAVUploadStagingSuffix, Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl"},
		{ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: "/Shared Łódź/.carlina-upload-4fhf7d97ff2e4cb7b4582d75.JXL", StagingSuffix: testDAVUploadStagingSuffix, Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl"},
		{ParentPath: testDAVUploadParent, FinalPath: "/Shared Łódź/Carlina łąka.png", StagingPath: testDAVUploadStaging, StagingSuffix: ".png", Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl"},
		{ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: "/Shared Łódź/nested/.carlina-upload-4fhf7d97ff2e4cb7b4582d75", Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl"},
		{ParentPath: testDAVUploadParent, FinalPath: "/Shared Łódź/Carlina%20łąka.jxl", StagingPath: testDAVUploadStaging, Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl"},
		{ParentPath: testDAVUploadParent + "/", FinalPath: testDAVUploadFinal, StagingPath: testDAVUploadStaging, Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl"},
		{ParentPath: testDAVUploadParent, FinalPath: testDAVUploadFinal, StagingPath: testDAVUploadStaging, Content: strings.NewReader(string(payload)), ContentLength: int64(len(payload)), MediaType: "image/jxl; charset=binary"},
	} {
		if _, err := client.UploadDAVFile(context.Background(), "canonical.user", "login@example.test", testDAVUploadPassword(), request); !errors.Is(err, ErrInvalidResponse) {
			t.Errorf("unsafe request error=%v", err)
		}
	}
}

func TestDAVUploadStagingNameBindsOnlySafeCanonicalSuffixesAndTokens(t *testing.T) {
	for _, test := range []struct {
		finalPath     string
		token         string
		stagingSuffix string
		want          string
	}{
		{finalPath: "/Shared Łódź/extensionless", token: "4fhf7d97ff2e4cb7b4582d75", stagingSuffix: ".jpg", want: ".carlina-upload-4fhf7d97ff2e4cb7b4582d75.jpg"},
		{finalPath: "/Shared Łódź/image.png", token: "4fhf7d97ff2e4cb7b4582d75", stagingSuffix: ".рng"},
		{finalPath: "/Shared Łódź/image.png", token: "4fhf7d97ff2e4cb7b4582d75", stagingSuffix: ".PNG"},
		{finalPath: "/Shared Łódź/image.png", token: "short", stagingSuffix: ".png"},
		{finalPath: "/Shared Łódź/image.png", token: "4fhf7d97ff2e4cb7b4582d75.png", stagingSuffix: ".png"},
		{finalPath: "/Shared Łódź/.carlina-upload-final.png", token: "4fhf7d97ff2e4cb7b4582d75", stagingSuffix: ".png"},
	} {
		stagingName, err := DAVUploadStagingName(test.finalPath, test.token, test.stagingSuffix)
		if test.want != "" {
			if err != nil || stagingName != test.want {
				t.Errorf("DAVUploadStagingName(%q, %q, %q) = %q, %v; want %q", test.finalPath, test.token, test.stagingSuffix, stagingName, err, test.want)
			}
			continue
		}
		if !errors.Is(err, ErrInvalidResponse) {
			t.Errorf("DAVUploadStagingName(%q, %q, %q) error = %v, want ErrInvalidResponse", test.finalPath, test.token, test.stagingSuffix, err)
		}
	}
}

func TestDAVUploadVerificationUsesServerSHA256OnlyWhenAdvertised(t *testing.T) {
	payload := []byte("digest verification")
	digest := testDAVUploadSHA256(payload)
	input := davUploadInput{length: int64(len(payload)), mediaType: "image/jxl", sha256: digest}
	regular := DAVEntry{ContentLength: &input.length, MediaType: input.mediaType}
	for _, test := range []struct {
		name    string
		object  davUploadObject
		wantErr error
	}{
		{name: "absent server hash is not a dependency", object: davUploadObject{entry: regular}},
		{name: "matching X-Hash", object: davUploadObject{entry: regular, xHash: "SHA256:" + digest}},
		{name: "matching checksums", object: davUploadObject{entry: regular, checksums: "sha-256=" + digest}},
		{name: "different X-Hash", object: davUploadObject{entry: regular, xHash: "sha256:" + strings.Repeat("0", 64)}, wantErr: ErrDAVPrecondition},
		{name: "malformed advertised sha256", object: davUploadObject{entry: regular, checksums: "sha256:broken"}, wantErr: ErrDAVPrecondition},
		{name: "collection is never a file", object: davUploadObject{entry: DAVEntry{IsCollection: true, ContentLength: &input.length, MediaType: input.mediaType}}, wantErr: ErrDAVPrecondition},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			err := verifyDAVUploadObject(test.object, input)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("verifyDAVUploadObject() error=%v want=%v", err, test.wantErr)
			}
		})
	}
}

func TestDAVUploadReaderRefusesShortDeclaredContent(t *testing.T) {
	reader := &davUploadReader{reader: strings.NewReader("two"), remaining: 5}
	_, err := io.ReadAll(reader)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short reader error=%v", err)
	}
	if err := reader.verify(""); !errors.Is(err, ErrDAVPrecondition) {
		t.Fatalf("short reader verification error=%v", err)
	}
}

func testDAVUploadClient(t *testing.T, server *httptest.Server) *Client {
	t.Helper()
	client, err := newLegacyClient(server.URL+"/nextcloud", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func testDAVUploadPassword() []byte {
	return []byte(strings.Repeat("s", 72))
}

func testDAVUploadSHA256(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

func writeDAVUploadTestPropfind(writer http.ResponseWriter, request *http.Request, object davUploadTestObject) {
	writer.Header().Set("Content-Type", "application/xml; charset=utf-8")
	writer.WriteHeader(http.StatusMultiStatus)
	resourceType := "<d:resourcetype/>"
	if object.collection {
		resourceType = "<d:resourcetype><d:collection/></d:resourcetype>"
	}
	_, _ = fmt.Fprintf(writer, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns"><d:response><d:href>%s</d:href><d:propstat><d:prop>%s`, request.URL.EscapedPath(), resourceType)
	if object.etag != "" {
		_, _ = fmt.Fprintf(writer, "<d:getetag>%s</d:getetag>", object.etag)
	}
	if !object.collection {
		_, _ = fmt.Fprintf(writer, "<d:getcontentlength>%d</d:getcontentlength><d:getcontenttype>%s</d:getcontenttype>", object.length, object.mediaType)
	}
	if object.fileID != "" {
		_, _ = fmt.Fprintf(writer, "<oc:fileid>%s</oc:fileid>", object.fileID)
	}
	if object.permissions != "" {
		_, _ = fmt.Fprintf(writer, "<oc:permissions>%s</oc:permissions>", object.permissions)
	}
	if object.checksum != "" {
		_, _ = fmt.Fprintf(writer, "<oc:checksums>%s</oc:checksums>", object.checksum)
	}
	_, _ = io.WriteString(writer, `</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
}
