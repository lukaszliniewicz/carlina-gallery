package nextcloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStatDAVObjectReturnsClosedExactProjection(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != "PROPFIND" || request.URL.Path != "/nextcloud/remote.php/dav/files/user/Photos/photo.jpg" || request.Header.Get("Depth") != "0" {
			t.Errorf("stat request = %s %s depth=%q", request.Method, request.URL.Path, request.Header.Get("Depth"))
		}
		requestBody, _ := io.ReadAll(request.Body)
		if !strings.Contains(string(requestBody), "<d:getcontenttype/>") || !strings.Contains(string(requestBody), "<d:getlastmodified/>") {
			t.Errorf("stat request did not ask for exact media/time properties: %s", requestBody)
		}
		assertTestAuthentication(t, request)
		writer.Header().Set("Content-Type", "application/xml")
		writer.WriteHeader(http.StatusMultiStatus)
		_, _ = fmt.Fprint(writer, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">
 <d:response><d:href>/nextcloud/remote.php/dav/files/user/Photos/photo.jpg</d:href>
  <d:propstat><d:prop><d:getetag>&quot;photo-v1&quot;</d:getetag><d:getcontentlength>1234</d:getcontentlength><d:getcontenttype>IMAGE/JPEG</d:getcontenttype><d:getlastmodified>Wed, 21 Oct 2015 07:28:00 GMT</d:getlastmodified><oc:fileid>991</oc:fileid><oc:permissions>RDNV</oc:permissions></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
 </d:response>
</d:multistatus>`)
	}))
	defer server.Close()
	client, err := newLegacyClient(server.URL+"/nextcloud", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	stat, err := client.StatDAVObject(context.Background(), "user", "login@example.test", []byte(strings.Repeat("s", 72)), DAVObjectStatRequest{Path: "/Photos/photo.jpg"})
	if err != nil {
		t.Fatal(err)
	}
	if stat.Path != "/Photos/photo.jpg" || stat.FileID != "991" || stat.ETag != `"photo-v1"` || stat.Bytes != 1234 || stat.MediaType != "image/jpeg" || stat.Permissions != "RDNV" || stat.ModifiedAt == nil || stat.ModifiedAt.UTC().Format(time.RFC3339) != "2015-10-21T07:28:00Z" {
		t.Fatalf("stat = %+v", stat)
	}
}

func TestStatDAVObjectRejectsMissingAndMalformedMediaType(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		value string
	}{
		{name: "missing"},
		{name: "not a media type", value: "not a media type"},
		{name: "parameters", value: "image/jpeg; charset=binary"},
		{name: "wildcard", value: "image/*"},
		{name: "newline", value: "image/jpeg&#xA;evil"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "application/xml")
				writer.WriteHeader(http.StatusMultiStatus)
				contentType := ""
				if test.value != "" {
					contentType = "<d:getcontenttype>" + test.value + "</d:getcontenttype>"
				}
				_, _ = fmt.Fprintf(writer, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">
 <d:response><d:href>/nextcloud/remote.php/dav/files/user/photo.jpg</d:href>
  <d:propstat><d:prop><d:getetag>&quot;photo-v1&quot;</d:getetag><d:getcontentlength>1234</d:getcontentlength>%s<oc:fileid>991</oc:fileid><oc:permissions>RDNV</oc:permissions></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
 </d:response>
</d:multistatus>`, contentType)
			}))
			client, err := newLegacyClient(server.URL+"/nextcloud", 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.StatDAVObject(context.Background(), "user", "login", []byte(strings.Repeat("s", 32)), DAVObjectStatRequest{Path: "/photo.jpg"})
			server.Close()
			if !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("StatDAVObject(media type %q) = %v, want ErrInvalidResponse", test.value, err)
			}
		})
	}
}

func TestStatDAVObjectRejectsMalformedLastModified(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"not an HTTP date", "2026-08-21T08:09:10Z", "Wed, 21 Oct 2015 07:28:00 GMT\nprivate"} {
		value := value
		t.Run(value, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "application/xml")
				writer.WriteHeader(http.StatusMultiStatus)
				_, _ = fmt.Fprintf(writer, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">
 <d:response><d:href>/nextcloud/remote.php/dav/files/user/photo.jpg</d:href>
  <d:propstat><d:prop><d:getetag>&quot;photo-v1&quot;</d:getetag><d:getcontentlength>1234</d:getcontentlength><d:getcontenttype>image/jpeg</d:getcontenttype><d:getlastmodified>%s</d:getlastmodified><oc:fileid>991</oc:fileid><oc:permissions>RDNV</oc:permissions></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
 </d:response>
</d:multistatus>`, value)
			}))
			client, err := newLegacyClient(server.URL+"/nextcloud", 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.StatDAVObject(context.Background(), "user", "login", []byte(strings.Repeat("s", 32)), DAVObjectStatRequest{Path: "/photo.jpg"})
			server.Close()
			if !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("StatDAVObject(last modified %q) = %v, want ErrInvalidResponse", value, err)
			}
		})
	}
}

func TestStatDAVObjectAllowsMissingLastModified(t *testing.T) {
	t.Parallel()
	client, err := newLegacyClient("https://nextcloud.example.test", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	root := client.endpoint("remote.php", "dav", "files", "user")
	stat, err := parseDAVObjectStat([]byte(`<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">
 <d:response><d:href>/remote.php/dav/files/user/photo.jpg</d:href>
  <d:propstat><d:prop><d:getetag>&quot;photo-v1&quot;</d:getetag><d:getcontentlength>1234</d:getcontentlength><d:getcontenttype>image/jpeg</d:getcontenttype><oc:fileid>991</oc:fileid><oc:permissions>RDNV</oc:permissions></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
 </d:response>
</d:multistatus>`), client, root, "/photo.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if stat.ModifiedAt != nil {
		t.Fatalf("missing last modified = %v, want nil", stat.ModifiedAt)
	}
}

func TestDeleteDAVObjectUsesIfMatchAndNeverSkipsTrashbin(t *testing.T) {
	t.Parallel()
	var seen bool
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		seen = true
		if request.Method != http.MethodDelete || request.URL.Path != "/nextcloud/remote.php/dav/files/user/photo.jpg" || request.Header.Get("If-Match") != `"photo-v1"` {
			t.Errorf("delete request = %s %s If-Match=%q", request.Method, request.URL.Path, request.Header.Get("If-Match"))
		}
		if value := request.Header.Get("X-NC-Skip-Trashbin"); value != "" {
			t.Errorf("X-NC-Skip-Trashbin = %q", value)
		}
		assertTestAuthentication(t, request)
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client, err := newLegacyClient(server.URL+"/nextcloud", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	err = client.DeleteDAVObject(context.Background(), "user", "login@example.test", []byte(strings.Repeat("s", 72)), DAVDeleteRequest{Path: "/photo.jpg", ExpectedETag: `"photo-v1"`})
	if err != nil || !seen {
		t.Fatalf("DeleteDAVObject() = %v, request seen=%t", err, seen)
	}
}

func TestDeleteDAVObjectClassifiesConditionalAndPermissionFailures(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		code int
		want error
	}{
		{name: "etag changed", code: http.StatusPreconditionFailed, want: ErrDAVPrecondition},
		{name: "permission", code: http.StatusForbidden, want: ErrDAVForbidden},
		{name: "missing", code: http.StatusNotFound, want: ErrDAVNotFound},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(test.code)
				_, _ = fmt.Fprint(writer, "private response details")
			}))
			client, err := newLegacyClient(server.URL, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			err = client.DeleteDAVObject(context.Background(), "user", "login", []byte(strings.Repeat("s", 32)), DAVDeleteRequest{Path: "/photo.jpg", ExpectedETag: `"photo-v1"`})
			server.Close()
			if !errors.Is(err, test.want) || strings.Contains(err.Error(), "private response") {
				t.Fatalf("DeleteDAVObject() = %v, want %v without body", err, test.want)
			}
		})
	}
}

func TestDAVMutationsNeverFollowRedirects(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		code int
		call func(*Client) error
	}{
		{
			name: "delete 307", code: http.StatusTemporaryRedirect,
			call: func(client *Client) error {
				return client.DeleteDAVObject(context.Background(), "user", "login", []byte(strings.Repeat("s", 32)), DAVDeleteRequest{Path: "/photo.jpg", ExpectedETag: `"photo-v1"`})
			},
		},
		{
			name: "restore 308", code: http.StatusPermanentRedirect,
			call: func(client *Client) error {
				return client.RestoreDAVTrashObject(context.Background(), "user", "login", []byte(strings.Repeat("s", 32)), DAVTrashEntry{Href: "/photo.d1", FileID: "17", Filename: "photo.jpg", OriginalLocation: "/Photos/photo.jpg", DeletionTime: time.Now().UTC()})
			},
		},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			var initial, redirected int
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/nextcloud/redirected" {
					redirected++
					writer.WriteHeader(http.StatusNoContent)
					return
				}
				initial++
				writer.Header().Set("Location", "/nextcloud/redirected")
				writer.WriteHeader(test.code)
			}))
			defer server.Close()
			client, err := newLegacyClient(server.URL+"/nextcloud", 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			err = test.call(client)
			if !errors.Is(err, ErrDAVRemote) {
				t.Fatalf("DAV mutation redirect error = %v, want ErrDAVRemote", err)
			}
			if initial != 1 || redirected != 0 {
				t.Fatalf("DAV mutation requests initial=%d redirected=%d, want 1/0", initial, redirected)
			}
		})
	}
}

func TestDAVTrashListingAndRestoreUseBoundedSafeAuthority(t *testing.T) {
	t.Parallel()
	var moved bool
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assertTestAuthentication(t, request)
		switch {
		case request.Method == "PROPFIND" && request.URL.Path == "/nextcloud/remote.php/dav/trashbin/user/trash":
			if request.Header.Get("Depth") != "1" {
				t.Errorf("trash Depth = %q", request.Header.Get("Depth"))
			}
			writer.Header().Set("Content-Type", "application/xml")
			writer.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(writer, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns" xmlns:nc="http://nextcloud.org/ns">
 <d:response><d:href>/nextcloud/remote.php/dav/trashbin/user/trash/</d:href><d:propstat><d:prop/><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
 <d:response><d:href>/nextcloud/remote.php/dav/trashbin/user/trash/photo%20raw.d42</d:href>
  <d:propstat><d:prop><nc:trashbin-filename>photo.jpg</nc:trashbin-filename><nc:trashbin-original-location>Photos/photo.jpg</nc:trashbin-original-location><nc:trashbin-deletion-time>2026-08-21T08:09:10+00:00</nc:trashbin-deletion-time><oc:fileid>trash-42</oc:fileid></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
 </d:response>
</d:multistatus>`)
		case request.Method == "MOVE" && request.URL.Path == "/nextcloud/remote.php/dav/trashbin/user/trash/photo raw.d42":
			moved = true
			wantDestination := server.URL + "/nextcloud/remote.php/dav/trashbin/user/restore/photo%20raw.d42"
			if request.Header.Get("Destination") != wantDestination || request.Header.Get("Overwrite") != "" {
				t.Errorf("restore headers Destination=%q Overwrite=%q", request.Header.Get("Destination"), request.Header.Get("Overwrite"))
			}
			if request.Header.Get("X-NC-Skip-Trashbin") != "" {
				t.Errorf("restore sent X-NC-Skip-Trashbin")
			}
			writer.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected request: %s %s", request.Method, request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := newLegacyClient(server.URL+"/nextcloud", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := client.ListDAVTrash(context.Background(), "user", "login@example.test", []byte(strings.Repeat("s", 72)))
	if err != nil || len(entries) != 1 {
		t.Fatalf("ListDAVTrash() = %+v, %v", entries, err)
	}
	entry := entries[0]
	if entry.Href != "/photo raw.d42" || entry.FileID != "trash-42" || entry.Filename != "photo.jpg" ||
		entry.OriginalLocation != "/Photos/photo.jpg" || entry.DeletionTime.UTC().Format(time.RFC3339) != "2026-08-21T08:09:10Z" {
		t.Fatalf("trash entry = %+v", entry)
	}
	if err := client.RestoreDAVTrashObject(context.Background(), "user", "login@example.test", []byte(strings.Repeat("s", 72)), entry); err != nil || !moved {
		t.Fatalf("RestoreDAVTrashObject() = %v, moved=%t", err, moved)
	}
}

func TestDAVTrashDeletionTimeAcceptsCanonicalUnixSeconds(t *testing.T) {
	t.Parallel()
	want := time.Date(2026, time.August, 21, 8, 9, 10, 0, time.UTC)
	unix := fmt.Sprintf("%d", want.Unix())
	parsed, err := parseDAVTrashDeletionTime(unix)
	if err != nil || !parsed.Equal(want) {
		t.Fatalf("parseDAVTrashDeletionTime(%q) = %v, %v; want %v", unix, parsed, err, want)
	}
	for _, value := range []string{
		"0", "01", "+1787299750", "-1787299750", "1787299750.0", " 1787299750", "1787299750 ",
		"9223372036854775808", "253402300800", "not-a-timestamp",
	} {
		if parsed, err := parseDAVTrashDeletionTime(value); err == nil {
			t.Errorf("parseDAVTrashDeletionTime(%q) = %v, nil; want invalid", value, parsed)
		}
	}
	if parsed, err := parseDAVTrashDeletionTime("2026-08-21T08:09:10+00:00"); err != nil || !parsed.Equal(want) {
		t.Fatalf("RFC3339 compatibility parse = %v, %v; want %v", parsed, err, want)
	}
}

func TestDAVTrashOriginalLocationCanonicalizesRelativeAndRootForms(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		value string
		want  string
	}{
		{value: "", want: "/"},
		{value: ".", want: "/"},
		{value: "/", want: "/"},
		{value: "Album/Sub", want: "/Album/Sub"},
		{value: "/Album/Sub", want: "/Album/Sub"},
		{value: "Album/Sub/", want: "/Album/Sub"},
		{value: " Album\\\t/Sub ", want: "/ Album\\\t/Sub "},
	} {
		test := test
		t.Run(test.value, func(t *testing.T) {
			got, err := normalizeDAVTrashOriginalLocation(test.value)
			if err != nil || got != test.want {
				t.Fatalf("normalizeDAVTrashOriginalLocation(%q) = %q, %v; want %q", test.value, got, err, test.want)
			}
		})
	}
	for _, value := range []string{
		"./", "/.", "../Album", "Album/../Photo", "/Album/../Photo", "Album//Photo", "Album\x00Photo",
	} {
		if got, err := normalizeDAVTrashOriginalLocation(value); err == nil {
			t.Errorf("normalizeDAVTrashOriginalLocation(%q) = %q, nil; want invalid", value, got)
		}
	}
}

func TestDAVTrashRejectsCrossRootNestedDuplicateAndMalformedResponses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		xml  string
	}{
		{name: "cross root", xml: `<d:multistatus xmlns:d="DAV:"><d:response><d:href>/nextcloud/remote.php/dav/trashbin/other/trash/a.d1</d:href></d:response></d:multistatus>`},
		{name: "nested", xml: `<d:multistatus xmlns:d="DAV:"><d:response><d:href>/nextcloud/remote.php/dav/trashbin/user/trash/a/b.d1</d:href></d:response></d:multistatus>`},
		{name: "duplicate", xml: `<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns" xmlns:nc="http://nextcloud.org/ns"><d:response><d:href>/nextcloud/remote.php/dav/trashbin/user/trash/a.d1</d:href><d:propstat><d:prop><nc:trashbin-filename>a</nc:trashbin-filename><nc:trashbin-original-location>/a</nc:trashbin-original-location><nc:trashbin-deletion-time>2026-08-21T08:09:10Z</nc:trashbin-deletion-time><oc:fileid>1</oc:fileid></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response><d:response><d:href>/nextcloud/remote.php/dav/trashbin/user/trash/a.d1</d:href></d:response></d:multistatus>`},
		{name: "missing properties", xml: `<d:multistatus xmlns:d="DAV:"><d:response><d:href>/nextcloud/remote.php/dav/trashbin/user/trash/a.d1</d:href><d:propstat><d:prop/><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "application/xml")
				writer.WriteHeader(http.StatusMultiStatus)
				_, _ = fmt.Fprint(writer, test.xml)
			}))
			client, err := newLegacyClient(server.URL+"/nextcloud", 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.ListDAVTrash(context.Background(), "user", "login", []byte(strings.Repeat("s", 32)))
			server.Close()
			if err == nil {
				t.Fatal("invalid trash listing was accepted")
			}
		})
	}
}

func TestDAVTrashClassifiesDisabledAndRestoreRemoteOutcomesWithoutSecrets(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		code int
		want error
	}{
		{name: "disabled", code: http.StatusNotFound, want: ErrDAVNotFound},
		{name: "permission", code: http.StatusForbidden, want: ErrDAVForbidden},
		{name: "precondition", code: http.StatusPreconditionFailed, want: ErrDAVPrecondition},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(test.code)
				_, _ = fmt.Fprint(writer, "password=do-not-leak")
			}))
			client, err := newLegacyClient(server.URL, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			entry := DAVTrashEntry{Href: "/a.d1", FileID: "1", Filename: "a", OriginalLocation: "/a", DeletionTime: time.Now().UTC()}
			if test.name == "disabled" || test.name == "permission" {
				_, err = client.ListDAVTrash(context.Background(), "user", "login", []byte(strings.Repeat("s", 32)))
			} else {
				err = client.RestoreDAVTrashObject(context.Background(), "user", "login", []byte(strings.Repeat("s", 32)), entry)
			}
			if !errors.Is(err, test.want) || strings.Contains(err.Error(), "do-not-leak") {
				t.Fatalf("error = %v, want %v without body", err, test.want)
			}
			server.Close()
		})
	}

	for _, code := range []int{http.StatusConflict, http.StatusInsufficientStorage} {
		code := code
		t.Run(fmt.Sprintf("restore-%d", code), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(code) }))
			defer server.Close()
			client, err := newLegacyClient(server.URL, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			entry := DAVTrashEntry{Href: "/a.d1", FileID: "1", Filename: "a", OriginalLocation: "/a", DeletionTime: time.Now().UTC()}
			err = client.RestoreDAVTrashObject(context.Background(), "user", "login", []byte(strings.Repeat("s", 32)), entry)
			if code == http.StatusInsufficientStorage {
				if !errors.Is(err, ErrDAVInsufficientStorage) {
					t.Fatalf("error = %v, want insufficient storage", err)
				}
			} else {
				var remote *DAVRemoteError
				if !errors.As(err, &remote) || remote.StatusCode != code {
					t.Fatalf("error = %v, want remote status %d", err, code)
				}
			}
		})
	}
}

func TestDAVTrashResponseBoundAndInputValidation(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusMultiStatus)
		_, _ = writer.Write([]byte(strings.Repeat("x", maxDAVTrashListingBytes+1)))
	}))
	defer server.Close()
	client, err := newLegacyClient(server.URL, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListDAVTrash(context.Background(), "user", "login", []byte(strings.Repeat("s", 32))); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("oversized trash response error = %v", err)
	}
	for _, input := range []DAVDeleteRequest{
		{Path: "/../photo.jpg", ExpectedETag: `"v1"`},
		{Path: "/photo.jpg", ExpectedETag: "weak"},
		{Path: "/photo.jpg", ExpectedETag: "\"line\nfeed\""},
	} {
		if err := client.DeleteDAVObject(context.Background(), "user", "login", []byte(strings.Repeat("s", 32)), input); !errors.Is(err, ErrInvalidResponse) {
			t.Fatalf("DeleteDAVObject(%+v) = %v", input, err)
		}
	}
}

func TestDAVTrashListingBoundCoversLargeAccounts(t *testing.T) {
	t.Parallel()

	if maxDAVTrashListingEntries < 25_000 {
		t.Fatalf("trash listing entry bound = %d, want at least 25000", maxDAVTrashListingEntries)
	}
	if maxDAVTrashListingBytes < 24<<20 {
		t.Fatalf("trash listing byte bound = %d, want at least 24 MiB", maxDAVTrashListingBytes)
	}
}

func TestNextcloudCapabilityProjectionIsClosedAndFailClosed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                string
		data                map[string]any
		wantUndelete        bool
		wantDeleteFromTrash bool
	}{
		{name: "nested", data: map[string]any{"files": map[string]any{"undelete": true, "delete_from_trash": true}}, wantUndelete: true, wantDeleteFromTrash: true},
		{name: "dotted", data: map[string]any{"files.undelete": true, "files.delete_from_trash": true}, wantUndelete: true, wantDeleteFromTrash: true},
		{name: "independent false", data: map[string]any{"files": map[string]any{"undelete": true, "delete_from_trash": false}}, wantUndelete: true, wantDeleteFromTrash: false},
		{name: "wrong type", data: map[string]any{"files": map[string]any{"undelete": "true", "delete_from_trash": true}}, wantUndelete: false, wantDeleteFromTrash: true},
	}
	for _, test := range cases {
		test := test
		t.Run(test.name, func(t *testing.T) {
			capabilities := make(map[string]json.RawMessage, len(test.data))
			for key, value := range test.data {
				encoded, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				capabilities[key] = encoded
			}
			if got := nextcloudCapabilityBool(capabilities, "files.undelete"); got != test.wantUndelete {
				t.Fatalf("undelete = %t, want %t", got, test.wantUndelete)
			}
			if got := nextcloudCapabilityBool(capabilities, "files.delete_from_trash"); got != test.wantDeleteFromTrash {
				t.Fatalf("delete_from_trash = %t, want %t", got, test.wantDeleteFromTrash)
			}
		})
	}
}
