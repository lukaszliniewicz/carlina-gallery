package nextcloud

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestListDAVDirectoryParsesBoundedNextcloudProperties(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != "PROPFIND" || request.URL.Path != "/nextcloud/remote.php/dav/files/canonical.user/Photos" {
			t.Errorf("request = %s %s", request.Method, request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		if request.Header.Get("Depth") != "1" {
			t.Errorf("Depth = %q", request.Header.Get("Depth"))
		}
		assertTestAuthentication(t, request)
		writer.Header().Set("Content-Type", "application/xml")
		writer.WriteHeader(http.StatusMultiStatus)
		_, _ = fmt.Fprint(writer, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns" xmlns:nc="http://nextcloud.org/ns">
 <d:response><d:href>/nextcloud/remote.php/dav/files/canonical.user/Photos/</d:href>
  <d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype><oc:fileid>10</oc:fileid><oc:permissions>RDNVCK</oc:permissions></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
 </d:response>
 <d:response><d:href>/nextcloud/remote.php/dav/files/canonical.user/Photos/Carlina%20%C5%82%C4%85ka.jxl</d:href>
  <d:propstat><d:prop><d:resourcetype/><d:getetag>&quot;abc&quot;</d:getetag><d:getcontentlength>1234</d:getcontentlength><d:getcontenttype>image/jxl; charset=binary</d:getcontenttype><d:getlastmodified>Wed, 21 Oct 2015 07:28:00 GMT</d:getlastmodified><oc:fileid>11</oc:fileid><oc:owner-id>canonical.user</oc:owner-id><nc:mount-type>home</nc:mount-type><nc:is-encrypted>0</nc:is-encrypted></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
  <d:propstat><d:prop><nc:mount-type>ignored</nc:mount-type></d:prop><d:status>HTTP/1.1 404 Not Found</d:status></d:propstat>
 </d:response>
</d:multistatus>`)
	}))
	defer server.Close()
	client, err := newLegacyClient(server.URL+"/nextcloud", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := client.ListDAVDirectory(context.Background(), "canonical.user", "login@example.test",
		[]byte(strings.Repeat("s", 72)), "/Photos/")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || !entries[0].IsCollection || entries[0].Path != "/Photos" || entries[0].FileID != "10" {
		t.Fatalf("directory entry = %+v", entries)
	}
	file := entries[1]
	if file.Path != "/Photos/Carlina łąka.jxl" || file.Name != "Carlina łąka.jxl" || file.FileID != "11" ||
		file.MediaType != "image/jxl" || file.ContentLength == nil || *file.ContentLength != 1234 ||
		file.ModifiedAt == nil || file.ModifiedAt.UTC().Format(time.RFC3339) != "2015-10-21T07:28:00Z" ||
		file.Encrypted == nil || *file.Encrypted || file.MountType != "home" {
		t.Fatalf("file entry = %+v", file)
	}
}

func TestListDAVDirectoryRejectsUntrustedResponseHref(t *testing.T) {
	t.Parallel()
	tests := []string{
		"https://attacker.invalid/remote.php/dav/files/user/Photos/a.jpg",
		"/nextcloud/remote.php/dav/files/other/Photos/a.jpg",
		"/nextcloud/remote.php/dav/files/user/Photos/nested/a.jpg",
		"/nextcloud/remote.php/dav/files/user/Photos/a%2Fb.jpg",
	}
	for _, href := range tests {
		href := href
		t.Run(href, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(http.StatusMultiStatus)
				_, _ = fmt.Fprintf(writer, `<d:multistatus xmlns:d="DAV:"><d:response><d:href>%s</d:href><d:propstat><d:prop><d:resourcetype/></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`, href)
			}))
			defer server.Close()
			client, err := newLegacyClient(server.URL+"/nextcloud", 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.ListDAVDirectory(context.Background(), "user", "login", []byte(strings.Repeat("s", 32)), "/Photos")
			if err == nil {
				t.Fatal("untrusted href was accepted")
			}
		})
	}
}

func TestListDAVDirectoryClassifiesAuthorizationAndMissing(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		status int
		want   error
	}{{http.StatusUnauthorized, ErrUnauthorized}, {http.StatusForbidden, ErrDAVForbidden}, {http.StatusNotFound, ErrDAVNotFound}} {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(test.status)
		}))
		client, err := newLegacyClient(server.URL, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.ListDAVDirectory(context.Background(), "user", "login", []byte(strings.Repeat("s", 32)), "/")
		server.Close()
		if !errors.Is(err, test.want) {
			t.Fatalf("status %d error = %v", test.status, err)
		}
	}
}

func TestOpenDAVFilePinsIdentityAndSupportsSingleRanges(t *testing.T) {
	t.Parallel()
	content := []byte{0xff, 0x0a, 1, 2, 3, 4, 5, 6, 7, 8}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/nextcloud/remote.php/dav/files/canonical.user/Photos/carlina.jxl" {
			t.Errorf("path = %q", request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		assertTestAuthentication(t, request)
		if request.Header.Get("If-Match") != `"source-v1"` {
			t.Errorf("If-Match = %q", request.Header.Get("If-Match"))
		}
		if request.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("Accept-Encoding = %q", request.Header.Get("Accept-Encoding"))
		}
		writer.Header().Set("ETag", `"source-v1"`)
		if request.Method == http.MethodHead {
			writer.Header().Set("Content-Type", "application/octet-stream")
		} else {
			writer.Header().Set("Content-Type", "image/jxl")
		}
		writer.Header().Set("Last-Modified", "Wed, 21 Oct 2015 07:28:00 GMT")
		if request.Header.Get("Range") == "bytes=2-5" {
			writer.Header().Set("Content-Range", "bytes 2-5/10")
			writer.Header().Set("Content-Length", "4")
			writer.WriteHeader(http.StatusPartialContent)
			if request.Method != http.MethodHead {
				_, _ = writer.Write(content[2:6])
			}
			return
		}
		writer.Header().Set("Content-Length", "10")
		if request.Method != http.MethodHead {
			_, _ = writer.Write(content)
		}
	}))
	defer server.Close()
	client, err := newLegacyClient(server.URL+"/nextcloud", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	full, err := client.OpenDAVFile(context.Background(), "canonical.user", "login@example.test",
		[]byte(strings.Repeat("s", 72)), DAVFileRequest{
			Method: http.MethodGet, Path: "/Photos/carlina.jxl", ExpectedETag: `"source-v1"`, ExpectedBytes: 10,
		})
	if err != nil {
		t.Fatal(err)
	}
	fullBody, err := io.ReadAll(full.Body)
	closeErr := full.Body.Close()
	if err != nil || closeErr != nil || !strings.EqualFold(full.MediaType, "image/jxl") ||
		full.StatusCode != http.StatusOK || full.ContentLength != 10 || full.TotalLength != 10 ||
		string(fullBody) != string(content) {
		t.Fatalf("full response = %+v, body=%v, read=%v, close=%v", full, fullBody, err, closeErr)
	}

	partial, err := client.OpenDAVFile(context.Background(), "canonical.user", "login@example.test",
		[]byte(strings.Repeat("s", 72)), DAVFileRequest{
			Method: http.MethodGet, Path: "/Photos/carlina.jxl", ExpectedETag: `"source-v1"`, ExpectedBytes: 10,
			Range: "bytes=2-5", IfRange: `"source-v1"`,
		})
	if err != nil {
		t.Fatal(err)
	}
	partialBody, err := io.ReadAll(partial.Body)
	_ = partial.Body.Close()
	if err != nil || partial.StatusCode != http.StatusPartialContent || partial.ContentLength != 4 ||
		partial.TotalLength != 10 || partial.ContentRange != "bytes 2-5/10" || string(partialBody) != string(content[2:6]) {
		t.Fatalf("partial response = %+v, body=%v, err=%v", partial, partialBody, err)
	}

	head, err := client.OpenDAVFile(context.Background(), "canonical.user", "login@example.test",
		[]byte(strings.Repeat("s", 72)), DAVFileRequest{
			Method: http.MethodHead, Path: "/Photos/carlina.jxl", ExpectedETag: `"source-v1"`, ExpectedBytes: 10,
		})
	if err != nil {
		t.Fatal(err)
	}
	_ = head.Body.Close()
	if head.StatusCode != http.StatusOK || head.ContentLength != 10 || head.LastModified == nil || head.MediaType != "" {
		t.Fatalf("HEAD response = %+v", head)
	}
}

func TestDAVOriginalValidatorsRejectAmbiguousHeaders(t *testing.T) {
	t.Parallel()
	for _, value := range []string{`"source-v1"`, `""`, `"opaque\\value"`} {
		if !validStrongDAVETag(value) {
			t.Errorf("validStrongDAVETag(%q) = false", value)
		}
	}
	for _, value := range []string{"", "*", "W/\"weak\"", "unquoted", `"embedded"quote"`, "\"line\nfeed\""} {
		if validStrongDAVETag(value) {
			t.Errorf("validStrongDAVETag(%q) = true", value)
		}
	}

	for _, value := range []string{"bytes +1-2/10", "bytes 1-+2/10", "bytes 1-2/+10", "bytes 1-2/*",
		"bytes 1-10/10", "bytes 2-1/10", "items 1-2/10"} {
		if _, _, _, err := parseDAVContentRange(value); !errors.Is(err, ErrInvalidResponse) {
			t.Errorf("parseDAVContentRange(%q) error = %v", value, err)
		}
	}
	start, end, total, err := parseDAVContentRange("bytes 1-2/10")
	if err != nil || start != 1 || end != 2 || total != 10 {
		t.Fatalf("parseDAVContentRange(valid) = %d, %d, %d, %v", start, end, total, err)
	}
}

func TestOpenDAVFileRejectsChangedOrMalformedRemoteState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		status  int
		headers map[string]string
		want    error
	}{
		{name: "changed", status: http.StatusPreconditionFailed, want: ErrDAVPrecondition},
		{name: "range", status: http.StatusRequestedRangeNotSatisfiable, want: ErrDAVRange},
		{name: "missing", status: http.StatusNotFound, want: ErrDAVNotFound},
		{name: "etag mismatch", status: http.StatusOK, headers: map[string]string{"ETag": `"source-v2"`, "Content-Type": "image/jxl", "Content-Length": "10"}, want: ErrDAVPrecondition},
		{name: "bad content range", status: http.StatusPartialContent, headers: map[string]string{"ETag": `"source-v1"`, "Content-Type": "image/jxl", "Content-Length": "4", "Content-Range": "bytes 2-9/10"}, want: ErrInvalidResponse},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				for name, value := range test.headers {
					writer.Header().Set(name, value)
				}
				writer.WriteHeader(test.status)
			}))
			defer server.Close()
			client, err := newLegacyClient(server.URL, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.OpenDAVFile(context.Background(), "user", "login", []byte(strings.Repeat("s", 32)), DAVFileRequest{
				Method: http.MethodGet, Path: "/photo.jxl", ExpectedETag: `"source-v1"`, ExpectedBytes: 10, Range: "bytes=2-5",
			})
			if !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestNormalizeDAVPath(t *testing.T) {
	t.Parallel()
	decomposed := "/Photos/Carlina\u0301"
	canonical, err := NormalizeDAVPath(decomposed + "/")
	if err != nil || canonical != "/Photos/Carliná" {
		t.Fatalf("NormalizeDAVPath() = %q, %v", canonical, err)
	}
	for _, value := range []string{"", "relative", "/a//b", "/a/../b", "/a\\b", "/a\x00b"} {
		if _, err := NormalizeDAVPath(value); err == nil {
			t.Errorf("path %q was accepted", value)
		}
	}
}

func TestParseDAVListingHandlesTenThousandImagesWithinBounds(t *testing.T) {
	t.Parallel()
	client, err := newLegacyClient("https://cloud.example.test", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var document strings.Builder
	document.Grow(4 << 20)
	document.WriteString(`<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">`)
	document.WriteString(`<d:response><d:href>/remote.php/dav/files/user/Photos/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype><oc:fileid>root</oc:fileid></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
	for index := 0; index < 10000; index++ {
		_, _ = fmt.Fprintf(&document, `<d:response><d:href>/remote.php/dav/files/user/Photos/image-%05d.jxl</d:href><d:propstat><d:prop><d:resourcetype/><d:getcontenttype>image/jxl</d:getcontenttype><oc:fileid>%d</oc:fileid></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`, index, index+1)
	}
	document.WriteString(`</d:multistatus>`)
	if document.Len() > maxDAVListingBytes {
		t.Fatalf("representative DAV document is unexpectedly oversized: %d", document.Len())
	}
	started := time.Now()
	entries, err := client.parseDAVListing([]byte(document.String()), client.endpoint("remote.php", "dav", "files", "user"), "/Photos")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 10001 || entries[10000].FileID != "10000" {
		t.Fatalf("parse 10k DAV listing = %d entries, final=%+v", len(entries), entries[len(entries)-1])
	}
	t.Logf("parsed %d bounded DAV responses (%d bytes) in %s", len(entries), document.Len(), time.Since(started))
}

func (client *Client) parseDAVListing(document []byte, davRoot *url.URL, requestedPath string) ([]DAVEntry, error) {
	listing, err := client.parseDAVListingDocument(document, davRoot, requestedPath, maxDAVListingEntries, true)
	if err != nil {
		return nil, err
	}
	return listing.Entries, nil
}
