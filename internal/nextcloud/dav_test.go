package nextcloud

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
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
  <d:propstat><d:prop><d:resourcetype/><d:getetag>&quot;abc&quot;</d:getetag><d:getcontentlength>1234</d:getcontentlength><d:getcontenttype>image/jxl; charset=binary</d:getcontenttype><d:getlastmodified>Wed, 21 Oct 2015 07:28:00 GMT</d:getlastmodified><oc:fileid>11</oc:fileid><nc:mount-type>home</nc:mount-type></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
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
		file.MountType != "home" {
		t.Fatalf("file entry = %+v", file)
	}
}

// davListing writes what Nextcloud answers for the folder /Photos of "user".
func davListing(responses ...string) string {
	return `<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">` +
		davListed("/remote.php/dav/files/user/Photos/", `<d:resourcetype><d:collection/></d:resourcetype><oc:fileid>1</oc:fileid>`) +
		strings.Join(responses, "") + `</d:multistatus>`
}

func davListed(href, properties string) string {
	return `<d:response><d:href>` + html.EscapeString(href) + `</d:href><d:propstat><d:prop>` + properties +
		`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`
}

func listDAVPhotos(t *testing.T, listing string) ([]DAVEntry, error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(writer, listing)
	}))
	defer server.Close()
	client, err := newLegacyClient(server.URL, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return client.ListDAVDirectory(t.Context(), "user", "login", []byte(strings.Repeat("s", 32)), "/Photos")
}

func TestAnEntryWithoutATypeIsUnreadable(t *testing.T) {
	t.Parallel()
	entries, err := listDAVPhotos(t, davListing(davListed("/remote.php/dav/files/user/Photos/in", `<oc:fileid>2</oc:fileid>`),
		davListed("/remote.php/dav/files/user/Photos/a.jpg", `<d:resourcetype/><oc:fileid>3</oc:fileid>`)))
	if err != nil || len(entries) != 3 || !entries[1].Unreadable || entries[1].FileID != "2" || entries[2].Unreadable {
		t.Errorf("%+v, %v", entries, err)
	}
}

func TestListDAVDirectoryKeepsNamesAsTheyAre(t *testing.T) {
	t.Parallel()
	names := []string{"end.jpg ", " start.jpg", "tab\there.jpg", `back\slash.jpg`, "100% #1 a?b&c.jpg", "a%2Fb.jpg",
		"Cafe\u0301.jpg", "Caf\u00e9.jpg", "new\nline.jpg"}
	var responses []string
	for _, name := range names {
		responses = append(responses, davListed("/remote.php/dav/files/user/Photos/"+url.PathEscape(name), ""))
	}
	entries, err := listDAVPhotos(t, davListing(responses...))
	if err != nil || len(entries) != len(names)+1 {
		t.Fatalf("listed %d entries, %v", len(entries), err)
	}
	for index, name := range names {
		if entry := entries[index+1]; entry.Name != name || entry.Path != "/Photos/"+name {
			t.Errorf("%q is listed as %q in %q", name, entry.Name, entry.Path)
		}
	}

	// The file has to be found again under the name of the listing.
	var asked []string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		asked = append(asked, strings.TrimPrefix(request.URL.Path, "/remote.php/dav/files/user/Photos/"))
		writer.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	client, err := newLegacyClient(server.URL, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries[1:] {
		if _, err := client.OpenDAVFile(t.Context(), "user", "login", []byte(strings.Repeat("s", 32)), DAVFileRequest{
			Method: http.MethodGet, Path: entry.Path, ExpectedETag: `"1"`, ExpectedBytes: 1,
		}); !errors.Is(err, ErrDAVNotFound) {
			t.Fatal(err)
		}
	}
	if !slices.Equal(asked, names) {
		t.Fatalf("asked for %q, want %q", asked, names)
	}
}

// One entry that the gallery cannot use does not spoil the folder.
func TestListDAVDirectoryNamesWhatItCannotUse(t *testing.T) {
	t.Parallel()
	const folder = "/remote.php/dav/files/user/Photos/"
	entries, err := listDAVPhotos(t, davListing(
		davListed(folder+"first.jpg", `<d:resourcetype/><oc:fileid>2</oc:fileid>`),
		davListed(folder+"%FF.jpg", ""),
		davListed(folder+strings.Repeat("%6Cong", 1500), ""),
		davListed(folder+"first.jpg", `<oc:fileid>3</oc:fileid>`),
		`<d:response><d:href>`+folder+`unreadable.jpg</d:href><d:propstat><d:prop/><d:status>HTTP/1.1 500 Internal Server Error</d:status></d:propstat></d:response>`,
		`<d:sync-token>something new</d:sync-token>`,
		davListed(folder+"odd.jpg", `<oc:fileid>4</oc:fileid><d:getlastmodified>yesterday</d:getlastmodified><d:getcontentlength>-1</d:getcontentlength><d:getcontenttype>;</d:getcontenttype>`),
	))
	if err != nil || len(entries) != 6 || entries[0].Path != "/Photos" || !entries[0].IsCollection {
		t.Fatalf("entries = %+v, %v", entries, err)
	}
	if entries[1].Path != "/Photos/first.jpg" || entries[1].FileID != "2" || entries[1].Unreadable {
		t.Errorf("the first file = %+v", entries[1])
	}
	for index, name := range []string{"\xff.jpg", strings.Repeat("long", 1500)} {
		if entry := entries[2+index]; entry != (DAVEntry{Name: name, BadName: true}) {
			t.Errorf("a file whose name cannot be stored = %+v", entry)
		}
	}
	// It must not look as if it were deleted.
	if entries[4].Path != "/Photos/unreadable.jpg" || !entries[4].Unreadable {
		t.Errorf("the file that Nextcloud could not read = %+v", entries[4])
	}
	if odd := entries[5]; odd.Path != "/Photos/odd.jpg" || odd.FileID != "4" || odd.ModifiedAt != nil || odd.ContentLength != nil || odd.MediaType != "" {
		t.Errorf("the file with odd properties = %+v", odd)
	}
}

// An answer that speaks of other places may have left out what is in this one.
func TestListDAVDirectoryRefusesOtherPlaces(t *testing.T) {
	t.Parallel()
	const folder = "/remote.php/dav/files/user/Photos/"
	for _, href := range []string{"https://attacker.example.com" + folder + "a.jpg", "/remote.php/dav/files/other/Photos/a.jpg",
		folder + "nested/a.jpg", folder + "nested/%FF.jpg", "/remote.php/dav/files/user/Other/%FF.jpg", folder + "a%2Fb.jpg", folder + "%2E%2E", folder + "a.jpg?b", ""} {
		entries, err := listDAVPhotos(t, davListing(davListed(folder+"first.jpg", `<oc:fileid>2</oc:fileid>`), davListed(href, "")))
		if entries != nil || !errors.Is(err, ErrInvalidResponse) && !errors.Is(err, ErrUnexpectedServer) {
			t.Errorf("%s: %d entries, %v", href, len(entries), err)
		}
	}
}

// What is missing in a listing counts as deleted, so half of one is an error.
func TestListDAVDirectoryWantsTheWholeListing(t *testing.T) {
	t.Parallel()
	valid := davListing(davListed("/remote.php/dav/files/user/Photos/a.jpg", ""))
	for name, listing := range map[string]string{
		"nothing":                    "",
		"another document":           `<html xmlns="http://www.w3.org/1999/xhtml"/>`,
		"no folder":                  `<d:multistatus xmlns:d="DAV:"></d:multistatus>`,
		"a file instead of a folder": `<d:multistatus xmlns:d="DAV:">` + davListed("/remote.php/dav/files/user/Photos", "") + `</d:multistatus>`,
		"an answer that ends early":  strings.TrimSuffix(valid, "</d:multistatus>"),
		"an entry that ends early":   valid[:len(valid)-60],
	} {
		if entries, err := listDAVPhotos(t, listing); entries != nil || !errors.Is(err, ErrInvalidResponse) {
			t.Errorf("%s: %d entries, %v", name, len(entries), err)
		}
	}
}

func TestListDAVDirectoryListsAFolderOfAnySize(t *testing.T) {
	t.Parallel()
	const files = 60000
	responses := make([]string, files)
	for index := range responses {
		responses[index] = davListed(fmt.Sprintf("/remote.php/dav/files/user/Photos/%s-%05d.jpg", strings.Repeat("a", 200), index),
			fmt.Sprintf(`<oc:fileid>%d</oc:fileid>`, index+2))
	}
	entries, err := listDAVPhotos(t, davListing(responses...))
	if err != nil || len(entries) != files+1 || entries[files].FileID != strconv.Itoa(files+1) {
		t.Fatalf("listed %d entries, %v", len(entries), err)
	}
}

// Nextcloud reads the whole folder before it answers. That may take longer than
// any other request.
func TestListDAVDirectoryWaitsForALargeFolder(t *testing.T) {
	t.Parallel()
	remote := newFakeNextcloud(t, "cloud.example.com")
	remote.beforeAnswer = func(string) { time.Sleep(1500 * time.Millisecond) }
	servers := serversFor(t, &fakeSetting{server: nextcloudsettings.Server{URL: "https://cloud.example.com"}}, remote)
	servers.timeout = time.Second
	connection, err := servers.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Client.Version(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("another request = %v, want it to give up", err)
	}
	// The answer is that there is no such folder.
	if _, err := connection.Client.ListDAVDirectory(t.Context(), "person", "person", []byte("app-password-0123456789"), "/Photos"); !errors.Is(err, ErrDAVNotFound) {
		t.Fatalf("list the folder = %v, want an answer", err)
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
			Range: "bytes=2-5",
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
	for value, want := range map[string]string{"/": "/", "/Photos/": "/Photos", "/ Photos /Cafe\u0301 ": "/ Photos /Cafe\u0301 "} {
		if got, err := NormalizeDAVPath(value); err != nil || got != want {
			t.Errorf("NormalizeDAVPath(%q) = %q, %v", value, got, err)
		}
	}
	for _, value := range []string{"", "relative", "//", "/a//b", "/a/../b", "/a\x00b", "/a\xffb", "/" + strings.Repeat("a", 2048)} {
		if _, err := NormalizeDAVPath(value); err == nil {
			t.Errorf("path %q was accepted", value)
		}
	}
}
