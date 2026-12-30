package nextcloud

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// DAVMoveRequest gives a file or folder another place. It never replaces anything.
type DAVMoveRequest struct {
	From, To string
	// ExpectedETag is that of a file. Nextcloud compares it at the moment of the move.
	// It does not do that for folders, so it is empty for one, and whoever moves a folder
	// has to look before.
	ExpectedETag string
}

// MoveDAVEntry moves a file or folder. ErrDAVPrecondition means that the file is another
// one by now, or that something is in the new place.
func (client *Client) MoveDAVEntry(ctx context.Context, userID, loginName string, password []byte, move DAVMoveRequest) error {
	from, fromErr := NormalizeDAVPath(move.From)
	to, toErr := NormalizeDAVPath(move.To)
	if fromErr != nil || toErr != nil || from == "/" || to == "/" {
		return ErrInvalidResponse
	}
	root := client.endpoint("remote.php", "dav", "files", userID)
	headers := map[string]string{"Destination": davPathURL(root, to).String(), "Overwrite": "F"}
	// A folder can go to another storage, and then Nextcloud copies everything in it.
	patient := client.listingClient
	if move.ExpectedETag != "" {
		if !validStrongDAVETag(move.ExpectedETag) {
			return ErrInvalidResponse
		}
		headers["If-Match"], patient = move.ExpectedETag, client.httpClient
	}
	return client.changeDAV(ctx, patient, userID, loginName, password, "MOVE", davPathURL(root, from), headers, http.StatusCreated)
}

// MakeDAVDirectory makes a folder in one that exists. If something has the name already,
// that is a DAVRemoteError with the status 405.
func (client *Client) MakeDAVDirectory(ctx context.Context, userID, loginName string, password []byte, directory string) error {
	directory, err := NormalizeDAVPath(directory)
	if err != nil || directory == "/" {
		return ErrInvalidResponse
	}
	root := client.endpoint("remote.php", "dav", "files", userID)
	return client.changeDAV(ctx, client.httpClient, userID, loginName, password, "MKCOL", davPathURL(root, directory), nil, http.StatusCreated)
}

// DeleteDAVDirectory moves a folder to the trash of Nextcloud with everything in it. If
// the server has no trash, it is gone for good, so the caller asks for that before.
func (client *Client) DeleteDAVDirectory(ctx context.Context, userID, loginName string, password []byte, directory string) error {
	directory, err := NormalizeDAVPath(directory)
	if err != nil || directory == "/" {
		return ErrInvalidResponse
	}
	root := client.endpoint("remote.php", "dav", "files", userID)
	return client.changeDAV(ctx, client.listingClient, userID, loginName, password, http.MethodDelete, davPathURL(root, directory), nil, http.StatusNoContent)
}

// changeDAV sends a request that changes something, once and to one address only.
func (client *Client) changeDAV(ctx context.Context, through *http.Client, userID, loginName string, password []byte,
	method string, target *url.URL, headers map[string]string, success int,
) error {
	if err := validateDAVCredentials(userID, loginName, password); err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, method, target.String(), http.NoBody)
	if err != nil {
		return fmt.Errorf("create a Nextcloud DAV %s request: %w", method, err)
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := withoutRedirects(through).Do(request)
	if err != nil {
		return fmt.Errorf("send a Nextcloud DAV %s request: %w", method, err)
	}
	defer response.Body.Close()
	if response.StatusCode != success {
		return classifyDAVStatus(method, response.StatusCode, response.Body)
	}
	return nil
}

// ListDAVTrashDirectory lists a folder in the trash, named by its Href there. Folders and
// files have their IDs, but not the ETags from before.
func (client *Client) ListDAVTrashDirectory(ctx context.Context, userID, loginName string, password []byte, href string) ([]DAVEntry, error) {
	return client.listDAV(ctx, client.endpoint("remote.php", "dav", "trashbin", userID, "trash"), userID, loginName, password, href)
}

const davFindBody = `<?xml version="1.0" encoding="UTF-8"?>
<d:searchrequest xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns"><d:basicsearch>
  <d:select><d:prop><d:resourcetype/><d:getetag/><d:getcontentlength/><d:getlastmodified/><oc:fileid/><oc:permissions/></d:prop></d:select>
  <d:from><d:scope><d:href>%s</d:href><d:depth>infinity</d:depth></d:scope></d:from>
  <d:where><d:eq><d:prop><oc:fileid/></d:prop><d:literal>%s</d:literal></d:eq></d:where>
  <d:orderby/>
</d:basicsearch></d:searchrequest>`

// FindDAVEntry finds a file or folder by its ID, wherever the person has it. It does not
// look into the trash. ErrDAVNotFound means that it is nowhere else, and ErrInvalidResponse
// also that it is somewhere with a name that cannot be used.
func (client *Client) FindDAVEntry(ctx context.Context, userID, loginName string, password []byte, fileID string) (DAVEntry, error) {
	if err := validateDAVCredentials(userID, loginName, password); err != nil {
		return DAVEntry{}, err
	}
	if fileID == "" || strings.Trim(fileID, "0123456789") != "" {
		return DAVEntry{}, ErrInvalidResponse
	}
	// Nextcloud takes this path as it is, and not as a part of an address.
	var scope strings.Builder
	if err := xml.EscapeText(&scope, []byte("/files/"+userID)); err != nil {
		return DAVEntry{}, fmt.Errorf("name the files of a person: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, "SEARCH", client.endpoint("remote.php", "dav").String()+"/",
		strings.NewReader(fmt.Sprintf(davFindBody, scope.String(), fileID)))
	if err != nil {
		return DAVEntry{}, fmt.Errorf("create a Nextcloud DAV search: %w", err)
	}
	request.Header.Set("Content-Type", "text/xml; charset=utf-8")
	client.setAuthenticatedHeaders(request, loginName, password)
	response, err := client.httpClient.Do(request)
	if err != nil {
		return DAVEntry{}, fmt.Errorf("search in Nextcloud: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusMultiStatus {
		return DAVEntry{}, classifyDAVStatus("SEARCH", response.StatusCode, response.Body)
	}
	var found struct {
		XMLName   xml.Name      `xml:"DAV: multistatus"`
		Responses []davResponse `xml:"DAV: response"`
	}
	if err := xml.NewDecoder(io.LimitReader(response.Body, maxDAVResponseBytes)).Decode(&found); err != nil {
		return DAVEntry{}, davReadError(err)
	}
	root := client.endpoint("remote.php", "dav", "files", userID)
	for _, response := range found.Responses {
		entry, err := client.davEntry(response, root, "")
		if err != nil {
			return DAVEntry{}, err
		}
		// A server that does not know this question may answer with everything.
		if entry.FileID != fileID {
			continue
		}
		if entry.BadName {
			return DAVEntry{}, ErrInvalidResponse
		}
		return entry, nil
	}
	return DAVEntry{}, ErrDAVNotFound
}
