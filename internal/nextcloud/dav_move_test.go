package nextcloud

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var testPassword = []byte(strings.Repeat("s", 72))

// answering is a client of a server that keeps the last request and gives one answer.
func answering(t *testing.T, status int, answer string) (*Client, func() (request *http.Request, body string)) {
	t.Helper()
	var last *http.Request
	var sent string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assertTestAuthentication(t, request)
		body, _ := io.ReadAll(request.Body)
		last, sent = request, string(body)
		writer.WriteHeader(status)
		_, _ = io.WriteString(writer, answer)
	}))
	t.Cleanup(server.Close)
	client, err := newLegacyClient(server.URL+"/nextcloud", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return client, func() (*http.Request, string) { return last, sent }
}

const login = "login@example.test"

func TestAMoveNeverReplacesAnything(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		send    func(*Client) error
		success int
		want    string
	}{
		"a file": {func(client *Client) error {
			return client.MoveDAVEntry(t.Context(), "user", login, testPassword, DAVMoveRequest{From: "/a #1?.jpg", To: "/100% ä/a.jpg", ExpectedETag: `"v1"`})
		}, http.StatusCreated, `MOVE /files/user/a%20%231%3F.jpg to /files/user/100%25%20%C3%A4/a.jpg, overwrite F, if "v1"`},
		"a folder": {func(client *Client) error {
			return client.MoveDAVEntry(t.Context(), "user", login, testPassword, DAVMoveRequest{From: "/2024", To: "/old/2024"})
		}, http.StatusCreated, `MOVE /files/user/2024 to /files/user/old/2024, overwrite F, if `},
		"a new folder": {func(client *Client) error {
			return client.MakeDAVDirectory(t.Context(), "user", login, testPassword, "/2024/new")
		}, http.StatusCreated, `MKCOL /files/user/2024/new to , overwrite , if `},
		"a folder that goes": {func(client *Client) error {
			return client.DeleteDAVDirectory(t.Context(), "user", login, testPassword, "/2024")
		}, http.StatusNoContent, `DELETE /files/user/2024 to , overwrite , if `},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, asked := answering(t, test.success, "")
			if err := test.send(client); err != nil {
				t.Fatal(err)
			}
			request, body := asked()
			const root = "/nextcloud/remote.php/dav"
			to := request.Header.Get("Destination")
			if to != "" {
				to = strings.TrimPrefix(to, "http://"+request.Host+root)
			}
			if got := fmt.Sprintf("%s %s to %s, overwrite %s, if %s", request.Method, strings.TrimPrefix(request.URL.EscapedPath(), root), to,
				request.Header.Get("Overwrite"), request.Header.Get("If-Match")); got != test.want || body != "" {
				t.Errorf("the request is\n%s\nwant\n%s", got, test.want)
			}
			if request.Header.Get("X-NC-Skip-Trashbin") != "" {
				t.Error("a folder is deleted for good")
			}
			for status, want := range map[int]error{
				http.StatusOK: ErrDAVRemote, http.StatusUnauthorized: ErrUnauthorized, http.StatusForbidden: ErrDAVForbidden, http.StatusNotFound: ErrDAVNotFound,
				http.StatusPreconditionFailed: ErrDAVPrecondition, http.StatusInsufficientStorage: ErrDAVInsufficientStorage,
				http.StatusLocked: ErrDAVRemote, http.StatusTemporaryRedirect: ErrDAVRemote,
			} {
				client, _ := answering(t, status, "somebody's private words")
				err := test.send(client)
				var remote *DAVRemoteError
				if !errors.Is(err, want) || errors.As(err, &remote) && remote.StatusCode != status || strings.Contains(err.Error(), "private") {
					t.Errorf("the answer %d: %v, want %v", status, err, want)
				}
			}
		})
	}
	client, asked := answering(t, http.StatusCreated, "")
	for _, move := range []DAVMoveRequest{{From: "/", To: "/a"}, {From: "/a", To: "/"}, {From: "/a", To: "/../b"}, {From: "a", To: "/b"}, {From: "/a", To: "/b", ExpectedETag: "weak"}} {
		if err := client.MoveDAVEntry(t.Context(), "user", login, testPassword, move); !errors.Is(err, ErrInvalidResponse) {
			t.Errorf("%+v: %v", move, err)
		}
	}
	if err := client.MakeDAVDirectory(t.Context(), "user", login, testPassword, "/"); !errors.Is(err, ErrInvalidResponse) {
		t.Errorf("make the root: %v", err)
	}
	if err := client.DeleteDAVDirectory(t.Context(), "user", login, testPassword, "/"); !errors.Is(err, ErrInvalidResponse) {
		t.Errorf("delete the root: %v", err)
	}
	if request, _ := asked(); request != nil {
		t.Errorf("%s was sent", request.Method)
	}
}

const foundEntries = `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">
 <d:response><d:href>/nextcloud/remote.php/dav/%s/</d:href>
  <d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype><oc:fileid>7</oc:fileid></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
 </d:response>
 <d:response><d:href>/nextcloud/remote.php/dav/%s/a%%20b.jpg</d:href>
  <d:propstat><d:prop><d:resourcetype/><d:getetag>"v1"</d:getetag><d:getcontentlength>3</d:getcontentlength><oc:fileid>42</oc:fileid></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
 </d:response>
</d:multistatus>`

func TestAFileIsFoundByItsID(t *testing.T) {
	t.Parallel()
	client, asked := answering(t, http.StatusMultiStatus, fmt.Sprintf(foundEntries, "files/o'neil%20&amp;%20co/deep/er", "files/o'neil%20&amp;%20co/deep/er"))
	entry, err := client.FindDAVEntry(t.Context(), "o'neil & co", login, testPassword, "42")
	if err != nil || entry.Path != "/deep/er/a b.jpg" || entry.FileID != "42" || entry.ETag != `"v1"` || entry.IsCollection {
		t.Fatalf("%+v, %v", entry, err)
	}
	request, body := asked()
	if request.Method != "SEARCH" || request.URL.Path != "/nextcloud/remote.php/dav/" || !strings.Contains(body, "<d:literal>42</d:literal>") ||
		!strings.Contains(body, "<d:href>/files/o&#39;neil &amp; co</d:href>") {
		t.Errorf("%s %s\n%s", request.Method, request.URL, body)
	}
	if folder, err := client.FindDAVEntry(t.Context(), "o'neil & co", login, testPassword, "7"); err != nil || folder.Path != "/deep/er" || !folder.IsCollection {
		t.Errorf("a folder: %+v, %v", folder, err)
	}
	if _, err := client.FindDAVEntry(t.Context(), "o'neil & co", login, testPassword, "43"); !errors.Is(err, ErrDAVNotFound) {
		t.Errorf("another file: %v", err)
	}
	// Nextcloud may answer with everything, and one name there may be unusable.
	client, _ = answering(t, http.StatusMultiStatus, strings.Replace(fmt.Sprintf(foundEntries, "files/user/deep", "files/user/deep"), "deep/</d:href>", "deep/%FF.jpg</d:href>", 1))
	if entry, err := client.FindDAVEntry(t.Context(), "user", login, testPassword, "42"); err != nil || entry.Path != "/deep/a b.jpg" {
		t.Errorf("beside a name that cannot be used: %+v, %v", entry, err)
	}
	client, _ = answering(t, http.StatusMultiStatus, strings.Replace(fmt.Sprintf(foundEntries, "files/user/deep", "files/user/deep"), "a%20b.jpg", "%FF.jpg", 1))
	if _, err := client.FindDAVEntry(t.Context(), "user", login, testPassword, "42"); !errors.Is(err, ErrInvalidResponse) {
		t.Errorf("a file that is there with a name that cannot be used: %v", err)
	}
	for _, id := range []string{"", "42</d:literal>", "4 2"} {
		if _, err := client.FindDAVEntry(t.Context(), "o'neil & co", login, testPassword, id); !errors.Is(err, ErrInvalidResponse) {
			t.Errorf("the ID %q: %v", id, err)
		}
	}
	client, _ = answering(t, http.StatusNotImplemented, "")
	if _, err := client.FindDAVEntry(t.Context(), "user", login, testPassword, "42"); !errors.Is(err, ErrDAVRemote) {
		t.Errorf("a server that cannot search: %v", err)
	}
	client, _ = answering(t, http.StatusMultiStatus, `<d:multistatus xmlns:d="DAV:">`)
	if _, err := client.FindDAVEntry(t.Context(), "user", login, testPassword, "42"); err == nil || errors.Is(err, ErrDAVNotFound) {
		t.Errorf("half an answer: %v", err)
	}
}

func TestAFolderInTheTrash(t *testing.T) {
	t.Parallel()
	client, asked := answering(t, http.StatusMultiStatus, fmt.Sprintf(foundEntries, "trashbin/user/trash/2024.d17/in", "trashbin/user/trash/2024.d17/in"))
	entries, err := client.ListDAVTrashDirectory(t.Context(), "user", login, testPassword, "/2024.d17/in")
	if err != nil || len(entries) != 2 || !entries[0].IsCollection || entries[1].FileID != "42" || entries[1].Path != "/2024.d17/in/a b.jpg" {
		t.Fatalf("%+v, %v", entries, err)
	}
	if request, _ := asked(); request.Method != "PROPFIND" || request.Header.Get("Depth") != "1" || request.URL.Path != "/nextcloud/remote.php/dav/trashbin/user/trash/2024.d17/in" {
		t.Errorf("%s %s", request.Method, request.URL)
	}
	client, asked = answering(t, http.StatusCreated, "")
	if err := client.RestoreDAVTrashObject(t.Context(), "user", login, testPassword, DAVTrashEntry{Href: "/2024.d17/in/a b.jpg", FileID: "42", Filename: "a b.jpg"}); err != nil {
		t.Fatal(err)
	}
	if request, _ := asked(); request.URL.Path != "/nextcloud/remote.php/dav/trashbin/user/trash/2024.d17/in/a b.jpg" || !strings.HasSuffix(request.Header.Get("Destination"), "/remote.php/dav/trashbin/user/restore/a%20b.jpg") {
		t.Errorf("%s to %s", request.URL, request.Header.Get("Destination"))
	}
}
