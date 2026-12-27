package mcpbridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
)

const (
	testAccessID  = "11111111-1111-4111-8111-111111111111"
	testLibraryID = "22222222-2222-4222-8222-222222222222"
	testRunID     = "33333333-3333-4333-8333-333333333333"
	testBatchID   = "44444444-4444-4444-8444-444444444444"
	testItemID    = "55555555-5555-4555-8555-555555555555"
	testToken     = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
)

func testConnection(endpoint string) Connection {
	return Connection{
		Version: connectionVersion, Endpoint: endpoint, AccessID: testAccessID,
		LibraryID: testLibraryID, Token: testToken, ExpiresAt: time.Now().Add(time.Hour).UTC(),
	}
}

func tinyJPEG(t *testing.T) []byte {
	t.Helper()
	imageData := image.NewRGBA(image.Rect(0, 0, 2, 3))
	imageData.Set(0, 0, color.RGBA{R: 200, G: 120, B: 80, A: 255})
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, imageData, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal("encode synthetic JPEG fixture")
	}
	return encoded.Bytes()
}

func TestEndpointRootValidation(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		valid    bool
	}{
		{name: "https origin", endpoint: "https://gallery.example", valid: true},
		{name: "https root slash", endpoint: "https://gallery.example/", valid: true},
		{name: "http ipv4 loopback", endpoint: "http://127.0.0.1:8080", valid: true},
		{name: "http ipv6 loopback", endpoint: "http://[::1]:8080", valid: true},
		{name: "http hostname", endpoint: "http://localhost:8080"},
		{name: "http public IP", endpoint: "http://192.0.2.1"},
		{name: "userinfo", endpoint: "https://user:pass@gallery.example"},
		{name: "path", endpoint: "https://gallery.example/api"},
		{name: "query", endpoint: "https://gallery.example?token=x"},
		{name: "fragment", endpoint: "https://gallery.example#x"},
		{name: "scheme", endpoint: "ftp://gallery.example"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := endpointRoot(test.endpoint)
			if got := err == nil; got != test.valid {
				t.Fatalf("endpointRoot(%q) valid = %t, want %t", test.endpoint, got, test.valid)
			}
		})
	}
}

func TestClientUsesFixedOperationAndAuthorizationHeader(t *testing.T) {
	var observedPath, observedQuery, observedAuthorization, observedAccept string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		observedPath = request.URL.Path
		observedQuery = request.URL.RawQuery
		observedAuthorization = request.Header.Get("Authorization")
		observedAccept = request.Header.Get("Accept")
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"assets":[],"next_cursor":""}`))
	}))
	defer server.Close()
	client, err := NewClient(testConnection(server.URL))
	if err != nil {
		t.Fatal("NewClient rejected valid test connection")
	}
	var output map[string]any
	if err := client.Call(context.Background(), "assets", analysis.AssetListInput{}, &output); err != nil {
		t.Fatalf("Call assets: %v", err)
	}
	if observedPath != "/api/v1/analysis/assets" || observedQuery != "" ||
		observedAuthorization != "Bearer "+testToken || observedAccept != "application/json" {
		t.Fatal("request did not use the fixed path and authorization header")
	}
	if _, ok := output["assets"].([]any); !ok {
		t.Fatal("response object was not decoded")
	}
	if err := client.Call(context.Background(), "../assets", analysis.AssetListInput{}, &output); !errors.Is(err, errUnsupportedOperation) {
		t.Fatal("unsupported operation was not rejected")
	}
}

func TestClientRejectsRedirectWithoutForwardingCredential(t *testing.T) {
	var redirected atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected.Add(1)
	}))
	defer second.Close()
	first := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer "+testToken {
			t.Error("configured endpoint did not receive the bearer header")
		}
		http.Redirect(writer, request, second.URL+"/capture", http.StatusTemporaryRedirect)
	}))
	defer first.Close()
	client, err := NewClient(testConnection(first.URL))
	if err != nil {
		t.Fatal("NewClient rejected valid test connection")
	}
	var output map[string]any
	err = client.Call(context.Background(), "context", struct{}{}, &output)
	var apiError endpointError
	if !errors.As(err, &apiError) || apiError.Status != http.StatusTemporaryRedirect || apiError.Code != "redirect_rejected" {
		t.Fatal("redirect did not return a safe status and code error")
	}
	if redirected.Load() != 0 {
		t.Fatal("redirect target received the credentialed request")
	}
}

func TestClientBoundsRequestAndResponse(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"response":"` + strings.Repeat("x", maxResponseBytes) + `"}`))
	}))
	defer server.Close()
	client, err := NewClient(testConnection(server.URL))
	if err != nil {
		t.Fatal("NewClient rejected valid test connection")
	}
	var output map[string]any
	if err := client.Call(context.Background(), "search", map[string]any{"query": strings.Repeat("x", maxRequestBytes)}, &output); !errors.Is(err, errInvalidRequest) {
		t.Fatal("oversized encoded request was not rejected")
	}
	if requests.Load() != 0 {
		t.Fatal("oversized request reached the endpoint")
	}
	if err := client.Call(context.Background(), "context", struct{}{}, &output); !errors.Is(err, errInvalidResponse) {
		t.Fatal("oversized response was not rejected")
	}
}

func TestClientErrorContainsOnlySafeStatusAndCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusUnauthorized)
		_, _ = writer.Write([]byte(`{"error":{"code":"not_authorized","message":"` + testToken + " private response body" + `"}}`))
	}))
	defer server.Close()
	client, err := NewClient(testConnection(server.URL))
	if err != nil {
		t.Fatal("NewClient rejected valid test connection")
	}
	var output map[string]any
	err = client.Call(context.Background(), "context", struct{}{}, &output)
	var apiError endpointError
	if !errors.As(err, &apiError) || apiError.Status != http.StatusUnauthorized || apiError.Code != "not_authorized" {
		t.Fatal("API status and safe code were not retained")
	}
	if strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), "private response body") {
		t.Fatal("API response content leaked through the error")
	}
}

func TestClientValidatesImageBytesAndHeaders(t *testing.T) {
	imageBytes := tinyJPEG(t)
	hash := sha256.Sum256(imageBytes)
	sha := hex.EncodeToString(hash[:])
	validHandler := func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Accept") != "image/jpeg" {
			t.Error("image request did not advertise its expected MIME type")
		}
		writer.Header().Set("Content-Type", "image/jpeg")
		writer.Header().Set("X-Carlina-Input-SHA256", sha)
		writer.Header().Set("X-Carlina-Input-Width", "2")
		writer.Header().Set("X-Carlina-Input-Height", "3")
		writer.Header().Set("X-Carlina-Item-ID", testItemID)
		_, _ = writer.Write(imageBytes)
	}
	server := httptest.NewServer(http.HandlerFunc(validHandler))
	defer server.Close()
	client, err := NewClient(testConnection(server.URL))
	if err != nil {
		t.Fatal("NewClient rejected valid test connection")
	}
	input := analysis.InputRequest{RunID: testRunID, BatchID: testBatchID, ItemID: testItemID, LeaseToken: "lease", InputSHA256: sha}
	var output analysis.Image
	if err := client.Call(context.Background(), "input", input, &output); err != nil {
		t.Fatalf("Call input: %v", err)
	}
	if output.ItemID != testItemID || output.SHA256 != sha || output.Width != 2 || output.Height != 3 || !bytes.Equal(output.Data, imageBytes) {
		t.Fatal("validated image did not preserve its metadata and bytes")
	}

	tests := []struct {
		name    string
		headers map[string]string
		body    []byte
	}{
		{name: "wrong MIME", headers: map[string]string{"Content-Type": "image/png", "X-Carlina-Input-SHA256": sha, "X-Carlina-Input-Width": "2", "X-Carlina-Input-Height": "3", "X-Carlina-Item-ID": testItemID}, body: imageBytes},
		{name: "wrong hash", headers: map[string]string{"Content-Type": "image/jpeg", "X-Carlina-Input-SHA256": strings.Repeat("0", 64), "X-Carlina-Input-Width": "2", "X-Carlina-Input-Height": "3", "X-Carlina-Item-ID": testItemID}, body: imageBytes},
		{name: "oversized dimensions", headers: map[string]string{"Content-Type": "image/jpeg", "X-Carlina-Input-SHA256": sha, "X-Carlina-Input-Width": "2561", "X-Carlina-Input-Height": "3", "X-Carlina-Item-ID": testItemID}, body: imageBytes},
		{name: "mismatched dimensions", headers: map[string]string{"Content-Type": "image/jpeg", "X-Carlina-Input-SHA256": sha, "X-Carlina-Input-Width": "1", "X-Carlina-Input-Height": "3", "X-Carlina-Item-ID": testItemID}, body: imageBytes},
		{name: "wrong item", headers: map[string]string{"Content-Type": "image/jpeg", "X-Carlina-Input-SHA256": sha, "X-Carlina-Input-Width": "2", "X-Carlina-Input-Height": "3", "X-Carlina-Item-ID": testRunID}, body: imageBytes},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stub := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				for name, value := range test.headers {
					writer.Header().Set(name, value)
				}
				_, _ = writer.Write(test.body)
			}))
			defer stub.Close()
			candidate, err := NewClient(testConnection(stub.URL))
			if err != nil {
				t.Fatal("NewClient rejected valid test connection")
			}
			var result analysis.Image
			if err := candidate.Call(context.Background(), "input", input, &result); !errors.Is(err, errInvalidResponse) {
				t.Fatal("invalid image response was accepted")
			}
		})
	}
}

func TestDecodeRequiresObject(t *testing.T) {
	for _, body := range []string{"[]", "null", "\"text\"", "{} {}"} {
		t.Run(body, func(t *testing.T) {
			var output map[string]any
			if err := decodeJSONObject([]byte(body), &output); !errors.Is(err, errInvalidResponse) {
				t.Fatal("non-object or multiple JSON values were accepted")
			}
		})
	}
}

func TestGenericObjectDecodePreservesIntegerPrecision(t *testing.T) {
	var output map[string]any
	if err := decodeJSONObject([]byte(`{"generation":9007199254740993}`), &output); err != nil {
		t.Fatal("decode JSON object")
	}
	if got, ok := output["generation"].(json.Number); !ok || got.String() != "9007199254740993" {
		t.Fatal("generic object decoding rounded a 64-bit integer")
	}
}

func TestSafeErrorCodeFilter(t *testing.T) {
	for _, value := range []string{"invalid_input", "analysis2_failed"} {
		if !safeErrorCode(value) {
			t.Fatalf("valid safe code %q rejected", value)
		}
	}
	for _, value := range []string{"Token123", "safe message", "<script>", "x\nlog", strings.Repeat("a", 65), ""} {
		if safeErrorCode(value) {
			t.Fatalf("unsafe code %q accepted", value)
		}
	}
}

func TestConnectionValidationRejectsExpiredOrMalformedCredential(t *testing.T) {
	connection := testConnection("https://gallery.example")
	if err := validateConnection(connection); err != nil {
		t.Fatal("valid synthetic connection rejected")
	}
	connection.Token = strings.TrimSuffix(connection.Token, "A")
	if err := validateConnection(connection); !errors.Is(err, errInvalidConnection) {
		t.Fatal("malformed token accepted")
	}
	connection = testConnection("https://gallery.example")
	connection.ExpiresAt = time.Now().Add(-time.Second)
	if err := validateConnection(connection); !errors.Is(err, errInvalidConnection) {
		t.Fatal("expired connection accepted")
	}
}

func TestImageResponseHashUsesRequestedDigest(t *testing.T) {
	imageBytes := tinyJPEG(t)
	actual := sha256.Sum256(imageBytes)
	actualSHA := hex.EncodeToString(actual[:])
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "image/jpeg")
		writer.Header().Set("X-Carlina-Input-SHA256", actualSHA)
		writer.Header().Set("X-Carlina-Input-Width", "2")
		writer.Header().Set("X-Carlina-Input-Height", "3")
		writer.Header().Set("X-Carlina-Item-ID", testItemID)
		_, _ = writer.Write(imageBytes)
	}))
	defer server.Close()
	client, err := NewClient(testConnection(server.URL))
	if err != nil {
		t.Fatal("NewClient rejected valid test connection")
	}
	input := analysis.InputRequest{RunID: testRunID, BatchID: testBatchID, ItemID: testItemID, LeaseToken: "lease", InputSHA256: strings.Repeat("0", 64)}
	var output analysis.Image
	if err := client.Call(context.Background(), "input", input, &output); !errors.Is(err, errInvalidResponse) {
		t.Fatal("image response with a digest different from the request was accepted")
	}
}

func TestClientBoundsImageResponse(t *testing.T) {
	body := bytes.Repeat([]byte("x"), maxImageBytes+1)
	hash := sha256.Sum256([]byte("synthetic-image-digest"))
	sha := hex.EncodeToString(hash[:])
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "image/jpeg")
		writer.Header().Set("X-Carlina-Input-SHA256", sha)
		writer.Header().Set("X-Carlina-Input-Width", "1")
		writer.Header().Set("X-Carlina-Input-Height", "1")
		writer.Header().Set("X-Carlina-Item-ID", testItemID)
		_, _ = writer.Write(body)
	}))
	defer server.Close()
	client, err := NewClient(testConnection(server.URL))
	if err != nil {
		t.Fatal("NewClient rejected valid test connection")
	}
	input := analysis.InputRequest{RunID: testRunID, BatchID: testBatchID, ItemID: testItemID, LeaseToken: "lease", InputSHA256: sha}
	var output analysis.Image
	if err := client.Call(context.Background(), "input", input, &output); !errors.Is(err, errInvalidResponse) {
		t.Fatal("oversized image response was accepted")
	}
}

func TestImageMetadataIsJSONObject(t *testing.T) {
	imageBytes := tinyJPEG(t)
	hash := sha256.Sum256(imageBytes)
	encodedHash := hex.EncodeToString(hash[:])
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "image/jpeg")
		writer.Header().Set("X-Carlina-Input-SHA256", encodedHash)
		writer.Header().Set("X-Carlina-Input-Width", "2")
		writer.Header().Set("X-Carlina-Input-Height", "3")
		writer.Header().Set("X-Carlina-Item-ID", testItemID)
		_, _ = writer.Write(imageBytes)
	}))
	defer server.Close()
	client, err := NewClient(testConnection(server.URL))
	if err != nil {
		t.Fatal("NewClient rejected valid test connection")
	}
	input := analysis.InputRequest{RunID: testRunID, BatchID: testBatchID, ItemID: testItemID, LeaseToken: "lease", InputSHA256: encodedHash}
	var output map[string]any
	if err := client.Call(context.Background(), "input", input, &output); err != nil {
		t.Fatalf("Call input: %v", err)
	}
	if output["item_id"] != testItemID || output["sha256"] != encodedHash {
		t.Fatal("image metadata was not decoded as an object")
	}
}
