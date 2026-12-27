package nextcloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	davPaginationTestUser  = "test-user"
	davPaginationTestLogin = "login@example.test"
)

type davPaginationTestRow struct {
	relativePath string
	collection   bool
	status       int
}

func TestListDAVDirectoryKeepsOrdinaryListingsUnpaged(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		assertDAVPaginationTestRequest(t, request, "PROPFIND", "")
		if request.Header.Get("X-NC-Paginate") != "" || request.URL.Path != davPaginationTestPath() {
			t.Errorf("ordinary DAV request = %s %s with paginate=%q", request.Method, request.URL.Path, request.Header.Get("X-NC-Paginate"))
		}
		writer.WriteHeader(http.StatusMultiStatus)
		_, _ = writer.Write(davPaginationTestXML(request.URL.Path, []davPaginationTestRow{{collection: true}}))
	}))
	defer server.Close()

	client := newDAVPaginationTestClient(t, server)
	entries, err := client.ListDAVDirectory(davPaginationTestContext(t), davPaginationTestUser, davPaginationTestLogin,
		davPaginationTestPassword(), "/Photos")
	if err != nil || len(entries) != 1 || !entries[0].IsCollection || entries[0].Path != "/Photos" {
		t.Fatalf("ListDAVDirectory() = %#v, %v", entries, err)
	}
	if requests.Load() != 1 {
		t.Fatalf("request count = %d, want one unpaged request and no OCS request", requests.Load())
	}
}

func TestListDAVDirectoryPaginatesAfterOversizedUnpagedResponse(t *testing.T) {
	var requests atomic.Int32
	const token = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa+/"
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		index := requests.Add(1)
		switch {
		case request.Method == http.MethodGet && request.URL.Path == "/ocs/v2.php/cloud/capabilities":
			assertDAVPaginationTestRequest(t, request, http.MethodGet, "")
			if index != 2 || request.URL.Query().Get("format") != "json" {
				t.Errorf("capabilities request order or query = %d, %s", index, request.URL.RawQuery)
			}
			writeDAVPaginationTestCapabilities(writer, 34, 0, 1)
		case request.Method == "PROPFIND" && request.URL.Path == davPaginationTestPath():
			if request.URL.RawQuery != "" {
				t.Errorf("DAV request changed URL query: %q", request.URL.RawQuery)
			}
			switch index {
			case 1:
				assertDAVPaginationTestRequest(t, request, "PROPFIND", "")
				initialRows := make([]davPaginationTestRow, 0, 18001)
				initialRows = append(initialRows, davPaginationTestRow{collection: true})
				for row := 0; row < 18000; row++ {
					name := strings.Repeat("capture-", 110) + fmt.Sprintf("%05d.jpg", row)
					initialRows = append(initialRows, davPaginationTestRow{relativePath: "/" + name})
				}
				initialDocument := davPaginationTestXML(request.URL.Path, initialRows)
				if len(initialDocument) <= maxDAVListingBytes || len(initialRows) >= maxDAVListingEntries {
					t.Fatalf("unpaged fixture size/count = %d/%d, want >16 MiB and <20,000 raw responses",
						len(initialDocument), len(initialRows))
				}
				writer.WriteHeader(http.StatusMultiStatus)
				_, _ = writer.Write(initialDocument)
			case 3:
				assertDAVPaginationTestRequest(t, request, "PROPFIND", "")
				assertDAVPaginationHeaders(t, request, "", "")
				rows := make([]davPaginationTestRow, 0, maxDAVPageEntries)
				rows = append(rows, davPaginationTestRow{collection: true})
				rows = append(rows, davPaginationTestRow{relativePath: "/denied", status: http.StatusNotFound})
				for index := 1; index < 999; index++ {
					rows = append(rows, davPaginationTestRow{relativePath: fmt.Sprintf("/item-%03d", index)})
				}
				if len(rows) != maxDAVPageEntries {
					t.Fatalf("first page fixture has %d raw rows", len(rows))
				}
				writer.Header().Set("X-NC-Paginate", "true")
				writer.Header().Set("X-NC-Paginate-Total", "1002")
				writer.Header().Set("X-NC-Paginate-Token", token)
				writer.WriteHeader(http.StatusMultiStatus)
				_, _ = writer.Write(davPaginationTestXML(request.URL.Path, rows))
			case 4:
				assertDAVPaginationTestRequest(t, request, "PROPFIND", "1000")
				assertDAVPaginationHeaders(t, request, "1000", token)
				writer.Header().Set("X-NC-Paginate", "true")
				// Cached Nextcloud pages may omit X-NC-Paginate-Token and Total.
				writer.WriteHeader(http.StatusMultiStatus)
				_, _ = writer.Write(davPaginationTestXML(request.URL.Path, []davPaginationTestRow{
					{relativePath: "/last-collection", collection: true},
					{relativePath: "/final-file"},
				}))
			default:
				t.Errorf("unexpected DAV request number %d", index)
				writer.WriteHeader(http.StatusInternalServerError)
			}
		default:
			t.Errorf("unexpected request %s %s", request.Method, request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := newDAVPaginationTestClient(t, server)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	entries, err := client.ListDAVDirectory(ctx, davPaginationTestUser, davPaginationTestLogin,
		davPaginationTestPassword(), "/Photos")
	if err != nil {
		t.Fatalf("ListDAVDirectory() after size overflow: %v", err)
	}
	if requests.Load() != 4 {
		t.Fatalf("request count = %d, want unpaged + capabilities + 2 pages", requests.Load())
	}
	if len(entries) != 1001 {
		t.Fatalf("projected entries = %d, want 1001 after omitting the unsuccessful raw row", len(entries))
	}
	if entries[0].Path != "/Photos" || !entries[0].IsCollection {
		t.Fatalf("root entry = %#v", entries[0])
	}
	if got := entries[len(entries)-2]; got.Path != "/Photos/last-collection" || !got.IsCollection {
		t.Fatalf("last collection = %#v", got)
	}
	if got := entries[len(entries)-1]; got.Path != "/Photos/final-file" || got.IsCollection {
		t.Fatalf("final file = %#v", got)
	}
}

func TestListDAVDirectoryPaginatesAfterRawResponseCountOverflow(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		index := requests.Add(1)
		switch {
		case request.Method == http.MethodGet && request.URL.Path == "/ocs/v2.php/cloud/capabilities":
			writeDAVPaginationTestCapabilities(writer, 34, 0, 1)
		case request.Method == "PROPFIND" && request.URL.Path == davPaginationTestPath():
			if index == 1 {
				rows := make([]davPaginationTestRow, 0, maxDAVListingEntries+1)
				rows = append(rows, davPaginationTestRow{collection: true})
				for row := 0; row < maxDAVListingEntries; row++ {
					rows = append(rows, davPaginationTestRow{relativePath: fmt.Sprintf("/compact-%05d", row)})
				}
				writer.WriteHeader(http.StatusMultiStatus)
				_, _ = writer.Write(davPaginationTestXML(request.URL.Path, rows))
				return
			}
			assertDAVPaginationHeaders(t, request, "", "")
			writer.Header().Set("X-NC-Paginate", "true")
			writer.Header().Set("X-NC-Paginate-Total", "1")
			writer.Header().Set("X-NC-Paginate-Token", strings.Repeat("b", 32))
			writer.WriteHeader(http.StatusMultiStatus)
			_, _ = writer.Write(davPaginationTestXML(request.URL.Path, []davPaginationTestRow{{collection: true}}))
		default:
			t.Errorf("unexpected request %s %s", request.Method, request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := newDAVPaginationTestClient(t, server)
	entries, err := client.ListDAVDirectory(davPaginationTestContext(t), davPaginationTestUser, davPaginationTestLogin,
		davPaginationTestPassword(), "/Photos")
	if err != nil || len(entries) != 1 || entries[0].Path != "/Photos" || !entries[0].IsCollection {
		t.Fatalf("ListDAVDirectory() after count overflow = %#v, %v", entries, err)
	}
	if requests.Load() != 3 {
		t.Fatalf("request count = %d, want unpaged + capabilities + one page", requests.Load())
	}
}

func TestListDAVDirectoryRejectsPaginationOnOlderVersion(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.Method == http.MethodGet {
			writeDAVPaginationTestCapabilities(writer, 32, 0, 1)
			return
		}
		body := davPaginationTestXML(request.URL.Path, []davPaginationTestRow{{collection: true}})
		writer.WriteHeader(http.StatusMultiStatus)
		_, _ = writer.Write(davPaginationOversizedBody(body))
	}))
	defer server.Close()

	client := newDAVPaginationTestClient(t, server)
	entries, err := client.ListDAVDirectory(davPaginationTestContext(t), davPaginationTestUser, davPaginationTestLogin,
		davPaginationTestPassword(), "/Photos")
	if len(entries) != 0 || !errors.Is(err, errDAVPaginationUnavailable) {
		t.Fatalf("ListDAVDirectory() older-version fallback = %#v, %v", entries, err)
	}
	if requests.Load() != 2 {
		t.Fatalf("request count = %d, want unpaged + capabilities and no paginated DAV request", requests.Load())
	}
}

func TestListDAVDirectoryDoesNotFallbackOnOtherInitialFailures(t *testing.T) {
	for _, test := range []struct {
		name       string
		status     int
		body       string
		wantErr    error
		wantStatus bool
	}{
		{name: "unauthorized", status: http.StatusUnauthorized, wantErr: ErrUnauthorized},
		{name: "server error", status: http.StatusInternalServerError, wantStatus: true},
		{name: "malformed XML", status: http.StatusMultiStatus, body: `<d:wrong xmlns:d="DAV:"/>`, wantErr: ErrInvalidResponse},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				writer.WriteHeader(test.status)
				_, _ = io.WriteString(writer, test.body)
			}))
			defer server.Close()
			client := newDAVPaginationTestClient(t, server)
			entries, err := client.ListDAVDirectory(davPaginationTestContext(t), davPaginationTestUser, davPaginationTestLogin,
				davPaginationTestPassword(), "/Photos")
			if entries != nil || err == nil {
				t.Fatalf("ListDAVDirectory() = %#v, %v", entries, err)
			}
			if test.wantErr != nil && !errors.Is(err, test.wantErr) {
				t.Fatalf("error = %v, want %v", err, test.wantErr)
			}
			if test.wantStatus && !strings.Contains(err.Error(), strconv.Itoa(test.status)) {
				t.Fatalf("error = %v, want status %d", err, test.status)
			}
			if requests.Load() != 1 {
				t.Fatalf("request count = %d, want no capabilities or pagination fallback", requests.Load())
			}
		})
	}
}

func TestDAVPaginationVersionQualification(t *testing.T) {
	for _, test := range []struct {
		name    string
		version map[string]any
		want    bool
	}{
		{name: "missing", version: nil},
		{name: "malformed major", version: map[string]any{"major": "34", "minor": 0, "micro": 1}},
		{name: "old", version: map[string]any{"major": 30, "minor": 0, "micro": 9}},
		{name: "31 too old", version: map[string]any{"major": 31, "minor": 0, "micro": 10}},
		{name: "31.0.11", version: map[string]any{"major": 31, "minor": 0, "micro": 11}, want: true},
		{name: "31 minor release", version: map[string]any{"major": 31, "minor": 1, "micro": 0}, want: true},
		{name: "32 too old", version: map[string]any{"major": 32, "minor": 0, "micro": 1}},
		{name: "32.0.2", version: map[string]any{"major": 32, "minor": 0, "micro": 2}, want: true},
		{name: "32 minor release", version: map[string]any{"major": 32, "minor": 1, "micro": 0}, want: true},
		{name: "33 and newer", version: map[string]any{"major": 33, "minor": 0, "micro": 0}, want: true},
		{name: "35.0.2", version: map[string]any{"major": 35, "minor": 0, "micro": 2}, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			capabilities := map[string]any{}
			if test.version != nil {
				capabilities["version"] = test.version
			}
			if got := supportsDAVPagination(capabilities); got != test.want {
				t.Fatalf("supportsDAVPagination(%#v) = %v, want %v", capabilities, got, test.want)
			}
		})
	}
}

func TestDAVPaginationHeadersAreBoundedAndStable(t *testing.T) {
	validToken := strings.Repeat("a", 30) + "+/"
	for _, test := range []struct {
		name    string
		headers http.Header
		first   bool
		wantErr bool
	}{
		{name: "first valid plus slash token", first: true, headers: davPaginationHeaders("1000", validToken, true)},
		{name: "total too large", first: true, headers: davPaginationHeaders("50001", validToken, true), wantErr: true},
		{name: "negative total", first: true, headers: davPaginationHeaders("-1", validToken, true), wantErr: true},
		{name: "nondigit total", first: true, headers: davPaginationHeaders("1.0", validToken, true), wantErr: true},
		{name: "oversized decimal", first: true, headers: davPaginationHeaders("000001", validToken, true), wantErr: true},
		{name: "missing total", first: true, headers: davPaginationHeaders("", validToken, true), wantErr: true},
		{name: "missing token", first: true, headers: davPaginationHeaders("1", "", true), wantErr: true},
		{name: "invalid token alphabet", first: true, headers: davPaginationHeaders("1", strings.Repeat("a", 31)+"=", true), wantErr: true},
		{name: "wrong token length", first: true, headers: davPaginationHeaders("1", strings.Repeat("a", 31), true), wantErr: true},
		{name: "missing paginate header", first: true, headers: davPaginationHeaders("1", validToken, false), wantErr: true},
		{name: "continuation omits stable metadata", headers: davPaginationHeaders("", "", true)},
		{name: "continuation keeps metadata", headers: davPaginationHeaders("1000", validToken, true)},
		{name: "continuation changed total", headers: davPaginationHeaders("1001", validToken, true), wantErr: true},
		{name: "continuation changed token", headers: davPaginationHeaders("", strings.Repeat("b", 32), true), wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			total, token, err := validateDAVPaginationHeaders(test.headers, test.first, validToken, 1000)
			if (err != nil) != test.wantErr {
				t.Fatalf("validateDAVPaginationHeaders() error = %v, wantErr %v", err, test.wantErr)
			}
			if err == nil && test.first && (total != 1000 || token != validToken) {
				t.Fatalf("first-page result = %d, %q", total, token)
			}
		})
	}
}

func TestPaginatedDAVPageCanContainOnlyUnsuccessfulResponses(t *testing.T) {
	var requests atomic.Int32
	const token = "cccccccccccccccccccccccccccccccc"
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		index := requests.Add(1)
		if request.Method != "PROPFIND" || request.URL.Path != davPaginationTestPath() {
			t.Errorf("unexpected request %s %s", request.Method, request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		if index == 1 {
			assertDAVPaginationHeaders(t, request, "", "")
			writer.Header().Set("X-NC-Paginate", "true")
			writer.Header().Set("X-NC-Paginate-Total", "1001")
			writer.Header().Set("X-NC-Paginate-Token", token)
			rows := make([]davPaginationTestRow, 0, maxDAVPageEntries)
			rows = append(rows, davPaginationTestRow{collection: true})
			for row := 0; row < maxDAVPageEntries-1; row++ {
				rows = append(rows, davPaginationTestRow{relativePath: fmt.Sprintf("/accepted-%04d", row)})
			}
			writer.WriteHeader(http.StatusMultiStatus)
			_, _ = writer.Write(davPaginationTestXML(request.URL.Path, rows))
			return
		}
		assertDAVPaginationHeaders(t, request, "1000", token)
		writer.Header().Set("X-NC-Paginate", "true")
		writer.WriteHeader(http.StatusMultiStatus)
		_, _ = writer.Write(davPaginationTestXML(request.URL.Path, []davPaginationTestRow{{relativePath: "/denied", status: http.StatusForbidden}}))
	}))
	defer server.Close()

	client := newDAVPaginationTestClient(t, server)
	root, target := davPaginationTestURLs(client)
	entries, err := client.listDAVDirectoryPaginated(davPaginationTestContext(t), target, root,
		davPaginationTestLogin, davPaginationTestPassword(), "/Photos")
	if err != nil {
		t.Fatalf("listDAVDirectoryPaginated() = %v", err)
	}
	if len(entries) != maxDAVPageEntries || requests.Load() != 2 {
		t.Fatalf("entries=%d requests=%d, want 1000 projections from 1001 raw rows across two pages", len(entries), requests.Load())
	}
}

func TestPaginatedDAVListingRejectsDuplicateCanonicalPathAcrossPages(t *testing.T) {
	var requests atomic.Int32
	const token = "dddddddddddddddddddddddddddddddd"
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		index := requests.Add(1)
		writer.Header().Set("X-NC-Paginate", "true")
		if index == 1 {
			writer.Header().Set("X-NC-Paginate-Total", "1001")
			writer.Header().Set("X-NC-Paginate-Token", token)
			rows := []davPaginationTestRow{{collection: true}, {relativePath: "/same"}}
			for row := 0; len(rows) < maxDAVPageEntries; row++ {
				rows = append(rows, davPaginationTestRow{relativePath: fmt.Sprintf("/duplicate-fill-%04d", row)})
			}
			writer.WriteHeader(http.StatusMultiStatus)
			_, _ = writer.Write(davPaginationTestXML(request.URL.Path, rows))
			return
		}
		writer.WriteHeader(http.StatusMultiStatus)
		_, _ = writer.Write(davPaginationTestXML(request.URL.Path, []davPaginationTestRow{{relativePath: "/same", status: http.StatusNotFound}}))
	}))
	defer server.Close()
	client := newDAVPaginationTestClient(t, server)
	root, target := davPaginationTestURLs(client)
	entries, err := client.listDAVDirectoryPaginated(davPaginationTestContext(t), target, root,
		davPaginationTestLogin, davPaginationTestPassword(), "/Photos")
	if entries != nil || !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("duplicate-path pagination result = %#v, %v", entries, err)
	}
}

func TestPaginatedDAVListingRejectsShortAndExtraPagesWithoutPartialEntries(t *testing.T) {
	for _, test := range []struct {
		name  string
		total string
		rows  []davPaginationTestRow
	}{
		{name: "short page", total: "2", rows: []davPaginationTestRow{{collection: true}}},
		{name: "empty page", total: "1"},
		{name: "extra page", total: "1", rows: []davPaginationTestRow{{collection: true}, {relativePath: "/extra"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				writer.Header().Set("X-NC-Paginate", "true")
				writer.Header().Set("X-NC-Paginate-Total", test.total)
				writer.Header().Set("X-NC-Paginate-Token", strings.Repeat("e", 32))
				writer.WriteHeader(http.StatusMultiStatus)
				_, _ = writer.Write(davPaginationTestXML(request.URL.Path, test.rows))
			}))
			defer server.Close()
			client := newDAVPaginationTestClient(t, server)
			root, target := davPaginationTestURLs(client)
			entries, err := client.listDAVDirectoryPaginated(davPaginationTestContext(t), target, root,
				davPaginationTestLogin, davPaginationTestPassword(), "/Photos")
			if entries != nil || !errors.Is(err, ErrInvalidResponse) || requests.Load() != 1 {
				t.Fatalf("pagination result = %#v, %v; requests=%d", entries, err, requests.Load())
			}
		})
	}
}

func TestPaginatedDAVListingRequiresSuccessfulRequestedRootCollection(t *testing.T) {
	for _, test := range []struct {
		name string
		rows []davPaginationTestRow
	}{
		{name: "root absent", rows: []davPaginationTestRow{{relativePath: "/child"}}},
		{name: "root properties unsuccessful", rows: []davPaginationTestRow{{collection: true, status: http.StatusNotFound}}},
		{name: "root is not a collection", rows: []davPaginationTestRow{{}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("X-NC-Paginate", "true")
				writer.Header().Set("X-NC-Paginate-Total", "1")
				writer.Header().Set("X-NC-Paginate-Token", strings.Repeat("k", 32))
				writer.WriteHeader(http.StatusMultiStatus)
				_, _ = writer.Write(davPaginationTestXML(request.URL.Path, test.rows))
			}))
			defer server.Close()
			client := newDAVPaginationTestClient(t, server)
			root, target := davPaginationTestURLs(client)
			entries, err := client.listDAVDirectoryPaginated(davPaginationTestContext(t), target, root,
				davPaginationTestLogin, davPaginationTestPassword(), "/Photos")
			if entries != nil || !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("invalid root result = %#v, %v", entries, err)
			}
		})
	}
}

func TestPaginatedDAVListingReturnsNoPartialResultsOnLateHTTPFailure(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var requests atomic.Int32
			server := davPaginationTwoPageFailureServer(t, &requests, status)
			defer server.Close()
			client := newDAVPaginationTestClient(t, server)
			root, target := davPaginationTestURLs(client)
			entries, err := client.listDAVDirectoryPaginated(davPaginationTestContext(t), target, root,
				davPaginationTestLogin, davPaginationTestPassword(), "/Photos")
			if entries != nil || err == nil || requests.Load() != 2 {
				t.Fatalf("late HTTP failure result = %#v, %v; requests=%d", entries, err, requests.Load())
			}
			if status == http.StatusUnauthorized && !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("late 401 error = %v, want ErrUnauthorized", err)
			}
		})
	}
}

func TestPaginatedDAVListingReturnsNoPartialResultsOnCancellation(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if requests.Add(1) == 1 {
			writer.Header().Set("X-NC-Paginate", "true")
			writer.Header().Set("X-NC-Paginate-Total", "1001")
			writer.Header().Set("X-NC-Paginate-Token", strings.Repeat("f", 32))
			rows := []davPaginationTestRow{{collection: true}}
			for row := 0; row < maxDAVPageEntries-1; row++ {
				rows = append(rows, davPaginationTestRow{relativePath: fmt.Sprintf("/cancel-%04d", row)})
			}
			writer.WriteHeader(http.StatusMultiStatus)
			_, _ = writer.Write(davPaginationTestXML(request.URL.Path, rows))
			return
		}
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	client := newDAVPaginationTestClient(t, server)
	root, target := davPaginationTestURLs(client)
	ctx, cancel := context.WithCancel(context.Background())
	transport := &davPaginationCancelRoundTripper{next: http.DefaultTransport, cancel: cancel}
	client.httpClient.Transport = transport
	entries, err := client.listDAVDirectoryPaginated(ctx, target, root,
		davPaginationTestLogin, davPaginationTestPassword(), "/Photos")
	if entries != nil || !errors.Is(err, context.Canceled) || requests.Load() != 1 || transport.calls.Load() != 2 {
		t.Fatalf("canceled pagination result = %#v, %v; serverRequests=%d transportCalls=%d",
			entries, err, requests.Load(), transport.calls.Load())
	}
}

func TestPaginatedDAVListingEnforcesAggregateDecodedBodyBound(t *testing.T) {
	const total = 5000
	const pageBytes = 13 << 20
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		index := requests.Add(1)
		offset := 0
		if rawOffset := request.Header.Get("X-NC-Paginate-Offset"); rawOffset != "" {
			parsed, err := strconv.Atoi(rawOffset)
			if err != nil {
				t.Errorf("invalid offset header %q", rawOffset)
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			offset = parsed
		}
		if offset != (int(index)-1)*maxDAVPageEntries {
			t.Errorf("page offset = %d, request index=%d", offset, index)
		}
		rows := make([]davPaginationTestRow, 0, maxDAVPageEntries)
		if offset == 0 {
			rows = append(rows, davPaginationTestRow{collection: true})
		}
		for len(rows) < maxDAVPageEntries {
			rows = append(rows, davPaginationTestRow{relativePath: fmt.Sprintf("/aggregate-%05d", offset+len(rows))})
		}
		if index == 1 {
			writer.Header().Set("X-NC-Paginate-Total", strconv.Itoa(total))
			writer.Header().Set("X-NC-Paginate-Token", strings.Repeat("g", 32))
		}
		writer.Header().Set("X-NC-Paginate", "true")
		writer.WriteHeader(http.StatusMultiStatus)
		body := davPaginationTestXML(request.URL.Path, rows)
		if len(body) > pageBytes {
			t.Fatalf("page fixture body is already %d bytes", len(body))
		}
		body = append(body, bytes.Repeat([]byte(" "), pageBytes-len(body))...)
		_, _ = writer.Write(body)
	}))
	defer server.Close()
	client := newDAVPaginationTestClient(t, server)
	root, target := davPaginationTestURLs(client)
	// This byte-bound fixture parses 65 MiB of padded XML under the race detector.
	// Give the test its own CPU budget so a slow runner reaches the aggregate
	// rejection. Caller cancellation is covered separately; the source worker's
	// 25-second remote deadline and per-request timeout are unchanged.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	entries, err := client.listDAVDirectoryPaginated(ctx, target, root,
		davPaginationTestLogin, davPaginationTestPassword(), "/Photos")
	if entries != nil || !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("aggregate-size result = %#v, %v", entries, err)
	}
	if requests.Load() != 5 {
		t.Fatalf("request count = %d, want failure after aggregate bytes cross 64 MiB", requests.Load())
	}
}

func TestParseDAVListingRequiresCompleteDAVMultistatusDocument(t *testing.T) {
	client, err := newLegacyClient("https://cloud.example.test", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	root := client.endpoint("remote.php", "dav", "files", davPaginationTestUser)
	valid := davPaginationTestXML(davPaginationTestPath(), []davPaginationTestRow{{collection: true}})
	for _, test := range []struct {
		name     string
		document []byte
		wantErr  bool
	}{
		{name: "valid with trailing comment and whitespace", document: append(append(valid, []byte(" \n<!-- end -->\t")...), []byte("\n")...)},
		{name: "wrong root", document: []byte(`<d:wrong xmlns:d="DAV:"/>`), wantErr: true},
		{name: "truncated XML", document: valid[:len(valid)-12], wantErr: true},
		{name: "trailing text", document: append(append([]byte(nil), valid...), []byte("unexpected")...), wantErr: true},
		{name: "second root", document: append(append([]byte(nil), valid...), valid...), wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			entries, err := client.parseDAVListing(test.document, root, "/Photos")
			if test.wantErr {
				if entries != nil || !errors.Is(err, ErrInvalidResponse) {
					t.Fatalf("parseDAVListing() = %#v, %v, want invalid response", entries, err)
				}
				return
			}
			if err != nil || len(entries) != 1 || !entries[0].IsCollection {
				t.Fatalf("parseDAVListing() = %#v, %v", entries, err)
			}
		})
	}
}

func davPaginationTwoPageFailureServer(t *testing.T, requests *atomic.Int32, lateStatus int) *httptest.Server {
	t.Helper()
	const token = "hhhhhhhhhhhhhhhhhhhhhhhhhhhhhhhh"
	return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if requests.Add(1) == 1 {
			writer.Header().Set("X-NC-Paginate", "true")
			writer.Header().Set("X-NC-Paginate-Total", "1001")
			writer.Header().Set("X-NC-Paginate-Token", token)
			rows := []davPaginationTestRow{{collection: true}}
			for row := 0; row < maxDAVPageEntries-1; row++ {
				rows = append(rows, davPaginationTestRow{relativePath: fmt.Sprintf("/late-%04d", row)})
			}
			writer.WriteHeader(http.StatusMultiStatus)
			_, _ = writer.Write(davPaginationTestXML(request.URL.Path, rows))
			return
		}
		writer.WriteHeader(lateStatus)
	}))
}

type davPaginationCancelRoundTripper struct {
	next   http.RoundTripper
	cancel context.CancelFunc
	calls  atomic.Int32
}

func (transport *davPaginationCancelRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if transport.calls.Add(1) == 2 {
		transport.cancel()
		return nil, request.Context().Err()
	}
	return transport.next.RoundTrip(request)
}

func newDAVPaginationTestClient(t *testing.T, server *httptest.Server) *Client {
	t.Helper()
	client, err := newLegacyClient(server.URL, 25*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func davPaginationTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func davPaginationTestPassword() []byte {
	return []byte(strings.Repeat("p", 32))
}

func davPaginationTestPath() string {
	return "/remote.php/dav/files/" + davPaginationTestUser + "/Photos"
}

func davPaginationTestURLs(client *Client) (*url.URL, *url.URL) {
	root := client.endpoint("remote.php", "dav", "files", davPaginationTestUser)
	target := *root
	target.Path = strings.TrimSuffix(root.Path, "/") + "/Photos"
	return root, &target
}

func assertDAVPaginationTestRequest(t *testing.T, request *http.Request, method string, offset string) {
	t.Helper()
	if request.Method != method {
		t.Errorf("request method = %q, want %q", request.Method, method)
	}
	if method == "PROPFIND" {
		if request.Header.Get("Depth") != "1" || request.Header.Get("Content-Type") != "application/xml; charset=utf-8" {
			t.Errorf("DAV request Depth/Content-Type = %q/%q", request.Header.Get("Depth"), request.Header.Get("Content-Type"))
		}
	}
	login, password, ok := request.BasicAuth()
	if !ok || login != davPaginationTestLogin || password != string(davPaginationTestPassword()) {
		t.Errorf("request did not use expected scoped basic authentication")
	}
	if request.Header.Get("OCS-APIRequest") != "true" {
		t.Errorf("request OCS-APIRequest = %q", request.Header.Get("OCS-APIRequest"))
	}
	if method == "PROPFIND" {
		if err := request.ParseForm(); err != nil || request.URL.RawQuery != "" {
			t.Errorf("DAV request changed URL query: %q", request.URL.RawQuery)
		}
		body, err := io.ReadAll(request.Body)
		if err != nil || string(body) != davListingPropfindBody {
			t.Errorf("DAV request body differs from the requested properties: readErr=%v", err)
		}
		if offset == "" {
			if request.Header.Get("X-NC-Paginate") != "" {
				// A paginated first page passes the empty offset and is identified by Count.
				if request.Header.Get("X-NC-Paginate-Count") != strconv.Itoa(maxDAVPageEntries) {
					t.Errorf("first-page Count = %q", request.Header.Get("X-NC-Paginate-Count"))
				}
			}
		} else if request.Header.Get("X-NC-Paginate") != "true" ||
			request.Header.Get("X-NC-Paginate-Count") != strconv.Itoa(maxDAVPageEntries) ||
			request.Header.Get("X-NC-Paginate-Offset") != offset {
			t.Errorf("continuation headers paginate/count/offset = %q/%q/%q",
				request.Header.Get("X-NC-Paginate"), request.Header.Get("X-NC-Paginate-Count"), request.Header.Get("X-NC-Paginate-Offset"))
		}
	}
}

func assertDAVPaginationHeaders(t *testing.T, request *http.Request, offset, token string) {
	t.Helper()
	if request.Header.Get("X-NC-Paginate") != "true" || request.Header.Get("X-NC-Paginate-Count") != strconv.Itoa(maxDAVPageEntries) {
		t.Errorf("pagination/count request headers = %q/%q", request.Header.Get("X-NC-Paginate"), request.Header.Get("X-NC-Paginate-Count"))
	}
	if offset == "" {
		if request.Header.Get("X-NC-Paginate-Offset") != "" || request.Header.Get("X-NC-Paginate-Token") != "" {
			t.Errorf("first page unexpectedly has continuation metadata")
		}
		return
	}
	if request.Header.Get("X-NC-Paginate-Offset") != offset || request.Header.Get("X-NC-Paginate-Token") != token {
		t.Errorf("continuation metadata changed: offset=%q token_matches=%v", request.Header.Get("X-NC-Paginate-Offset"), request.Header.Get("X-NC-Paginate-Token") == token)
	}
}

func davPaginationTestXML(requestPath string, rows []davPaginationTestRow) []byte {
	var builder strings.Builder
	builder.WriteString(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:">`)
	for _, row := range rows {
		builder.WriteString(`<d:response><d:href>`)
		builder.WriteString(requestPath)
		builder.WriteString(row.relativePath)
		builder.WriteString(`</d:href>`)
		if row.status == 0 || row.status == http.StatusOK {
			builder.WriteString(`<d:propstat><d:prop><d:resourcetype>`)
			if row.collection {
				builder.WriteString(`<d:collection/>`)
			}
			builder.WriteString(`</d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>`)
		} else {
			builder.WriteString(`<d:propstat><d:prop/><d:status>HTTP/1.1 `)
			builder.WriteString(strconv.Itoa(row.status))
			builder.WriteString(` Failed</d:status></d:propstat>`)
		}
		builder.WriteString(`</d:response>`)
	}
	builder.WriteString(`</d:multistatus>`)
	return []byte(builder.String())
}

func davPaginationOversizedBody(body []byte) []byte {
	target := maxDAVListingBytes + 1
	if len(body) >= target {
		return body[:target]
	}
	return append(append([]byte(nil), body...), bytes.Repeat([]byte(" "), target-len(body))...)
}

func davPaginationHeaders(total, token string, paginate bool) http.Header {
	headers := make(http.Header)
	if paginate {
		headers.Set("X-NC-Paginate", "true")
	}
	if total != "" {
		headers.Set("X-NC-Paginate-Total", total)
	}
	if token != "" {
		headers.Set("X-NC-Paginate-Token", token)
	}
	return headers
}

func writeDAVPaginationTestCapabilities(writer http.ResponseWriter, major, minor, micro int) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(writer).Encode(map[string]any{
		"ocs": map[string]any{
			"meta": map[string]any{"status": "ok", "statuscode": 200},
			"data": map[string]any{
				"version":      map[string]any{"major": major, "minor": minor, "micro": micro},
				"capabilities": map[string]any{},
			},
		},
	})
}

func TestDAVListingInternalPageErrorDoesNotExposeContinuationToken(t *testing.T) {
	const token = "iiiiiiiiiiiiiiiiiiiiiiiiiiiiiiii"
	const changedToken = "jjjjjjjjjjjjjjjjjjjjjjjjjjjjjjjj"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if requests.Add(1) == 1 {
			writer.Header().Set("X-NC-Paginate", "true")
			writer.Header().Set("X-NC-Paginate-Total", "1001")
			writer.Header().Set("X-NC-Paginate-Token", token)
			rows := []davPaginationTestRow{{collection: true}}
			for row := 0; row < maxDAVPageEntries-1; row++ {
				rows = append(rows, davPaginationTestRow{relativePath: fmt.Sprintf("/changed-token-%04d", row)})
			}
			writer.WriteHeader(http.StatusMultiStatus)
			_, _ = writer.Write(davPaginationTestXML(request.URL.Path, rows))
			return
		}
		assertDAVPaginationHeaders(t, request, "1000", token)
		writer.Header().Set("X-NC-Paginate", "true")
		writer.Header().Set("X-NC-Paginate-Token", changedToken)
		writer.WriteHeader(http.StatusMultiStatus)
		_, _ = writer.Write(davPaginationTestXML(request.URL.Path, []davPaginationTestRow{{relativePath: "/last"}}))
	}))
	defer server.Close()
	client := newDAVPaginationTestClient(t, server)
	root, target := davPaginationTestURLs(client)
	entries, err := client.listDAVDirectoryPaginated(davPaginationTestContext(t), target, root,
		davPaginationTestLogin, davPaginationTestPassword(), "/Photos")
	if entries != nil || !errors.Is(err, ErrInvalidResponse) || strings.Contains(err.Error(), token) ||
		strings.Contains(err.Error(), changedToken) || requests.Load() != 2 {
		t.Fatalf("changed-token result = %#v, %v; requests=%d", entries, err, requests.Load())
	}
}

func TestDAVPaginationTokenGrammarAllowsBase64AlphabetWithoutPadding(t *testing.T) {
	if !validDAVPaginationToken(strings.Repeat("a", 30) + "+/") {
		t.Fatal("32-character Nextcloud token using + and / was rejected")
	}
	for _, token := range []string{
		strings.Repeat("a", 31) + "=",
		strings.Repeat("a", 31) + " ",
		strings.Repeat("a", 31) + "\n",
		strings.Repeat("a", 33),
	} {
		if validDAVPaginationToken(token) {
			t.Fatalf("invalid token accepted")
		}
	}
}
