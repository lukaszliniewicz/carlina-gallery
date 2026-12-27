package nextcloud

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// A trash listing is metadata only. Keep its XML envelope bounded even
	// when a server has a very large trash bin or returns an accidental body.
	maxDAVTrashListingBytes = 32 << 20
	// A retained development account already exceeds twenty thousand Trashbin
	// entries. Keep reconciliation bounded while allowing a practical margin
	// above that observed supported-DAV response.
	maxDAVTrashListingEntries = 50_000
	maxDAVTrashPropertyBytes  = 4096
	// time.Time's useful, portable UTC range ends at the final second of year
	// 9999. Nextcloud's integer deletion property is Unix seconds, so reject
	// absurd future/overflow values before converting it.
	maxDAVTrashUnixSeconds int64 = 253402300799
)

var (
	ErrDAVRemote              = errors.New("nextcloud DAV remote error")
	ErrDAVInsufficientStorage = errors.New("nextcloud DAV storage is insufficient")
)

// DAVRemoteError classifies an HTTP response which is not part of one of the
// explicitly supported DAV outcomes. It never retains the remote response
// body, which may contain private server details.
type DAVRemoteError struct {
	Operation  string
	StatusCode int
}

func (err *DAVRemoteError) Error() string {
	if err == nil {
		return ErrDAVRemote.Error()
	}
	return fmt.Sprintf("nextcloud DAV %s failed with HTTP status %d", err.Operation, err.StatusCode)
}

func (err *DAVRemoteError) Unwrap() error { return ErrDAVRemote }

// DAVObjectStat is the closed, exact identity projection used by a source
// adapter. Path is canonical and relative to the authenticated user's Files
// root; it is not a browser-safe URL.
type DAVObjectStat struct {
	Path        string
	FileID      string
	ETag        string
	Bytes       int64
	MediaType   string
	ModifiedAt  *time.Time
	Permissions string
}

// DAVObjectStatRequest identifies one exact Files object for a Depth-0
// PROPFIND.
type DAVObjectStatRequest struct {
	Path string
}

// DAVDeleteRequest binds a conditional delete to the exact observed object.
type DAVDeleteRequest struct {
	Path         string
	ExpectedETag string
}

// DAVTrashEntry is returned by ListDAVTrash and is accepted by
// RestoreDAVTrashObject. Href is a canonical path relative to the user's
// trash root, not an arbitrary response href. The fields are deliberately
// suitable for persistence in a private source-mutation intent; restore
// revalidates the path against the current client and user root.
type DAVTrashEntry struct {
	Href             string
	FileID           string
	Filename         string
	OriginalLocation string
	DeletionTime     time.Time
}

func (client *Client) StatDAVObject(ctx context.Context, userID, loginName string, password []byte,
	input DAVObjectStatRequest) (DAVObjectStat, error) {
	if err := validateDAVCredentials(userID, loginName, password); err != nil {
		return DAVObjectStat{}, err
	}
	canonicalPath, err := NormalizeDAVPath(input.Path)
	if err != nil {
		return DAVObjectStat{}, ErrInvalidResponse
	}
	davRoot := client.endpoint("remote.php", "dav", "files", userID)
	target := davPathURL(davRoot, canonicalPath)
	body := bytes.NewBufferString(`<?xml version="1.0" encoding="UTF-8"?>
<d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">
  <d:prop><d:getetag/><d:getcontentlength/><d:getcontenttype/><d:getlastmodified/><oc:fileid/><oc:permissions/></d:prop>
</d:propfind>`)
	request, err := http.NewRequestWithContext(ctx, "PROPFIND", target.String(), body)
	if err != nil {
		return DAVObjectStat{}, fmt.Errorf("create Nextcloud DAV stat request: %w", err)
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	request.Header.Set("Content-Type", "application/xml; charset=utf-8")
	request.Header.Set("Depth", "0")
	response, err := client.httpClient.Do(request)
	if err != nil {
		return DAVObjectStat{}, fmt.Errorf("stat Nextcloud DAV object: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusMultiStatus {
		return DAVObjectStat{}, classifyDAVStatus("stat", response.StatusCode, response.Body)
	}
	document, err := readBoundedDAVBody(response.Body, maxDAVResponseBytes)
	if err != nil {
		return DAVObjectStat{}, fmt.Errorf("read Nextcloud DAV stat: %w", err)
	}
	stat, err := parseDAVObjectStat(document, client, davRoot, canonicalPath)
	if err != nil {
		return DAVObjectStat{}, fmt.Errorf("parse Nextcloud DAV stat: %w", err)
	}
	return stat, nil
}

func (client *Client) DeleteDAVObject(ctx context.Context, userID, loginName string, password []byte,
	input DAVDeleteRequest) error {
	if err := validateDAVCredentials(userID, loginName, password); err != nil {
		return err
	}
	canonicalPath, err := NormalizeDAVPath(input.Path)
	if err != nil || canonicalPath == "/" {
		return ErrInvalidResponse
	}
	etag, err := boundedDAVText(input.ExpectedETag, 1024)
	if err != nil || !validStrongDAVETag(etag) {
		return ErrInvalidResponse
	}
	davRoot := client.endpoint("remote.php", "dav", "files", userID)
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, davPathURL(davRoot, canonicalPath).String(), http.NoBody)
	if err != nil {
		return fmt.Errorf("create Nextcloud DAV delete request: %w", err)
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	request.Header.Set("If-Match", etag)
	// Deliberately do not send X-NC-Skip-Trashbin. The connector contract is
	// the server's supported trashbin transition, not permanent deletion.
	response, err := client.davMutationHTTPClient().Do(request)
	if err != nil {
		return fmt.Errorf("delete Nextcloud DAV object: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return classifyDAVStatus("delete", response.StatusCode, response.Body)
	}
	return nil
}

// ListDAVTrash performs one bounded Depth-1 PROPFIND of the authenticated
// user's trash root. The root response itself is omitted; every returned
// entry is an immediate child with all required trash metadata.
func (client *Client) ListDAVTrash(ctx context.Context, userID, loginName string, password []byte) ([]DAVTrashEntry, error) {
	if err := validateDAVCredentials(userID, loginName, password); err != nil {
		return nil, err
	}
	trashRoot := client.endpoint("remote.php", "dav", "trashbin", userID, "trash")
	body := bytes.NewBufferString(`<?xml version="1.0" encoding="UTF-8"?>
<d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns" xmlns:nc="http://nextcloud.org/ns">
  <d:prop><nc:trashbin-filename/><nc:trashbin-original-location/><nc:trashbin-deletion-time/><oc:fileid/></d:prop>
</d:propfind>`)
	request, err := http.NewRequestWithContext(ctx, "PROPFIND", trashRoot.String(), body)
	if err != nil {
		return nil, fmt.Errorf("create Nextcloud DAV trash request: %w", err)
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	request.Header.Set("Content-Type", "application/xml; charset=utf-8")
	request.Header.Set("Depth", "1")
	response, err := client.httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("list Nextcloud DAV trash: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusMultiStatus {
		return nil, classifyDAVStatus("trash listing", response.StatusCode, response.Body)
	}
	document, err := readBoundedDAVBody(response.Body, maxDAVTrashListingBytes)
	if err != nil {
		return nil, fmt.Errorf("read Nextcloud DAV trash: %w", err)
	}
	entries, err := parseDAVTrashListing(document, client, trashRoot)
	if err != nil {
		return nil, fmt.Errorf("parse Nextcloud DAV trash: %w", err)
	}
	return entries, nil
}

// RestoreDAVTrashObject moves exactly one previously returned trash item to
// the authenticated user's restore root. Nextcloud resolves the original
// location from its trash metadata. The destination is the special virtual
// restore collection, whose Sabre implementation requires the default
// overwrite behavior even though it never overwrites a caller-selected path.
func (client *Client) RestoreDAVTrashObject(ctx context.Context, userID, loginName string, password []byte,
	entry DAVTrashEntry) error {
	if err := validateDAVCredentials(userID, loginName, password); err != nil {
		return err
	}
	trashRoot := client.endpoint("remote.php", "dav", "trashbin", userID, "trash")
	if err := validateDAVTrashEntry(entry); err != nil {
		return err
	}
	source := davPathURL(trashRoot, entry.Href)
	destinationRoot := client.endpoint("remote.php", "dav", "trashbin", userID, "restore")
	trashBasename := path.Base(entry.Href)
	if trashBasename == "." || trashBasename == "/" || trashBasename == "" {
		return ErrInvalidResponse
	}
	destination := davPathURL(destinationRoot, "/"+trashBasename)
	request, err := http.NewRequestWithContext(ctx, "MOVE", source.String(), http.NoBody)
	if err != nil {
		return fmt.Errorf("create Nextcloud DAV restore request: %w", err)
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	request.Header.Set("Destination", destination.String())
	response, err := client.davMutationHTTPClient().Do(request)
	if err != nil {
		return fmt.Errorf("restore Nextcloud DAV object: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated && response.StatusCode != http.StatusNoContent {
		return classifyDAVStatus("restore", response.StatusCode, response.Body)
	}
	return nil
}

func (client *Client) davMutationHTTPClient() *http.Client {
	copy := *client.httpClient
	// DELETE and MOVE are exact-target destructive requests. A 307/308 would
	// otherwise replay the authenticated method at a server-selected location.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &copy
}

func validateDAVCredentials(userID, loginName string, password []byte) error {
	if validateIdentifier(userID, 512) != nil || validateIdentifier(loginName, 512) != nil ||
		len(password) < 16 || len(password) > 4096 {
		return ErrInvalidResponse
	}
	return nil
}

func davPathURL(root *url.URL, relative string) *url.URL {
	copy := *root
	copy.Path = strings.TrimSuffix(root.Path, "/") + relative
	copy.RawPath = ""
	copy.RawQuery = ""
	copy.Fragment = ""
	return &copy
}

func classifyDAVStatus(operation string, status int, body io.Reader) error {
	if body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(body, maxDAVResponseBytes))
	}
	switch status {
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusForbidden:
		return ErrDAVForbidden
	case http.StatusNotFound:
		return ErrDAVNotFound
	case http.StatusPreconditionFailed:
		return ErrDAVPrecondition
	case http.StatusInsufficientStorage:
		return ErrDAVInsufficientStorage
	default:
		return &DAVRemoteError{Operation: operation, StatusCode: status}
	}
}

func readBoundedDAVBody(body io.Reader, maximum int64) ([]byte, error) {
	document, err := io.ReadAll(io.LimitReader(body, maximum+1))
	if err != nil {
		return nil, fmt.Errorf("read bounded DAV response: %w", err)
	}
	if int64(len(document)) > maximum {
		return nil, ErrInvalidResponse
	}
	return document, nil
}

type davObjectStatDocument struct {
	Responses []davObjectStatResponse `xml:"response"`
}

type davObjectStatResponse struct {
	Href      string              `xml:"href"`
	Propstats []davObjectPropstat `xml:"propstat"`
}

type davObjectPropstat struct {
	Status string            `xml:"status"`
	Prop   davObjectProperty `xml:"prop"`
}

type davObjectProperty struct {
	FileID       string `xml:"fileid"`
	ETag         string `xml:"getetag"`
	ContentSize  string `xml:"getcontentlength"`
	ContentType  string `xml:"getcontenttype"`
	LastModified string `xml:"getlastmodified"`
	Permissions  string `xml:"permissions"`
}

func parseDAVObjectStat(document []byte, client *Client, davRoot *url.URL, requestedPath string) (DAVObjectStat, error) {
	var payload davObjectStatDocument
	decoder := xml.NewDecoder(bytes.NewReader(document))
	decoder.Strict = true
	if err := decoder.Decode(&payload); err != nil || len(payload.Responses) != 1 {
		return DAVObjectStat{}, ErrInvalidResponse
	}
	item := payload.Responses[0]
	resolved, err := client.resolveDAVHref(item.Href, davRoot, requestedPath)
	if err != nil || resolved != requestedPath {
		return DAVObjectStat{}, ErrInvalidResponse
	}
	var property davObjectProperty
	successes := 0
	for _, propstat := range item.Propstats {
		if !davStatusIs(propstat.Status, http.StatusOK) {
			continue
		}
		successes++
		property = propstat.Prop
	}
	if successes != 1 {
		return DAVObjectStat{}, ErrInvalidResponse
	}
	fileID, err := boundedDAVText(property.FileID, 512)
	if err != nil || fileID == "" || validateIdentifier(fileID, 512) != nil {
		return DAVObjectStat{}, ErrInvalidResponse
	}
	etag, err := boundedDAVText(property.ETag, 1024)
	if err != nil || !validStrongDAVETag(etag) {
		return DAVObjectStat{}, ErrInvalidResponse
	}
	permissions, err := boundedDAVText(property.Permissions, 256)
	if err != nil || permissions == "" {
		return DAVObjectStat{}, ErrInvalidResponse
	}
	contentSize := strings.TrimSpace(property.ContentSize)
	if contentSize == "" || contentSize != property.ContentSize {
		return DAVObjectStat{}, ErrInvalidResponse
	}
	byteCount, err := strconv.ParseInt(contentSize, 10, 64)
	if err != nil || byteCount < 0 {
		return DAVObjectStat{}, ErrInvalidResponse
	}
	mediaType, err := normalizeDAVUploadMediaType(property.ContentType)
	if err != nil {
		return DAVObjectStat{}, ErrInvalidResponse
	}
	var modifiedAt *time.Time
	if rawModified := strings.TrimSpace(property.LastModified); rawModified != "" {
		modified, err := http.ParseTime(rawModified)
		if err != nil {
			return DAVObjectStat{}, ErrInvalidResponse
		}
		modified = modified.UTC()
		modifiedAt = &modified
	}
	return DAVObjectStat{Path: requestedPath, FileID: fileID, ETag: etag, Bytes: byteCount, MediaType: mediaType, ModifiedAt: modifiedAt, Permissions: permissions}, nil
}

type davTrashDocument struct {
	Responses []davTrashResponse `xml:"response"`
}

type davTrashResponse struct {
	Href      string             `xml:"href"`
	Propstats []davTrashPropstat `xml:"propstat"`
}

type davTrashPropstat struct {
	Status string           `xml:"status"`
	Prop   davTrashProperty `xml:"prop"`
}

type davTrashProperty struct {
	Filename         string `xml:"trashbin-filename"`
	OriginalLocation string `xml:"trashbin-original-location"`
	DeletionTime     string `xml:"trashbin-deletion-time"`
	FileID           string `xml:"fileid"`
}

func parseDAVTrashListing(document []byte, client *Client, trashRoot *url.URL) ([]DAVTrashEntry, error) {
	var payload davTrashDocument
	decoder := xml.NewDecoder(bytes.NewReader(document))
	decoder.Strict = true
	if err := decoder.Decode(&payload); err != nil || len(payload.Responses) == 0 || len(payload.Responses) > maxDAVTrashListingEntries {
		return nil, ErrInvalidResponse
	}
	entries := make([]DAVTrashEntry, 0, len(payload.Responses))
	seen := make(map[string]struct{}, len(payload.Responses))
	for _, item := range payload.Responses {
		href, err := resolveDAVTrashHref(item.Href, client, trashRoot)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seen[href]; duplicate {
			return nil, ErrInvalidResponse
		}
		seen[href] = struct{}{}
		if href == "/" {
			continue
		}
		var property davTrashProperty
		successes := 0
		for _, propstat := range item.Propstats {
			if !davStatusIs(propstat.Status, http.StatusOK) {
				continue
			}
			successes++
			property = propstat.Prop
		}
		if successes != 1 {
			return nil, ErrInvalidResponse
		}
		entry, err := normalizeDAVTrashEntry(href, property)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	// A compliant Depth-1 listing includes the requested collection. Accepting
	// a child-only response is useful for compatible proxies; every returned
	// child still undergoes the same strict validation.
	return entries, nil
}

func resolveDAVTrashHref(rawHref string, client *Client, trashRoot *url.URL) (string, error) {
	rawHref = strings.TrimSpace(rawHref)
	if rawHref == "" || len(rawHref) > 8192 {
		return "", ErrInvalidResponse
	}
	parsed, err := url.Parse(rawHref)
	if err != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", ErrInvalidResponse
	}
	if parsed.IsAbs() && !client.sameServerURL(parsed) {
		return "", ErrUnexpectedServer
	}
	escaped := strings.ToLower(parsed.EscapedPath())
	if strings.Contains(escaped, "%2f") || strings.Contains(escaped, "%5c") {
		return "", ErrInvalidResponse
	}
	rootPath := strings.TrimSuffix(trashRoot.Path, "/")
	if parsed.Path != rootPath && !strings.HasPrefix(parsed.Path, rootPath+"/") {
		return "", ErrUnexpectedServer
	}
	relative := strings.TrimPrefix(parsed.Path, rootPath)
	if relative == "" {
		return "/", nil
	}
	canonical, err := NormalizeDAVPath(relative)
	if err != nil {
		return "", ErrInvalidResponse
	}
	if canonical == "/" {
		return "/", nil
	}
	if strings.Count(strings.TrimPrefix(canonical, "/"), "/") != 0 {
		return "", ErrInvalidResponse
	}
	return canonical, nil
}

func normalizeDAVTrashEntry(href string, property davTrashProperty) (DAVTrashEntry, error) {
	filename, err := boundedDAVText(property.Filename, maxDAVTrashPropertyBytes)
	if err != nil || filename == "" || strings.ContainsAny(filename, "/\\") {
		return DAVTrashEntry{}, ErrInvalidResponse
	}
	originalPath, err := normalizeDAVTrashOriginalLocation(property.OriginalLocation)
	if err != nil {
		return DAVTrashEntry{}, ErrInvalidResponse
	}
	fileID, err := boundedDAVText(property.FileID, 512)
	if err != nil || fileID == "" || validateIdentifier(fileID, 512) != nil {
		return DAVTrashEntry{}, ErrInvalidResponse
	}
	deletionTime, err := parseDAVTrashDeletionTime(property.DeletionTime)
	if err != nil {
		return DAVTrashEntry{}, ErrInvalidResponse
	}
	return DAVTrashEntry{
		Href: href, FileID: fileID, Filename: filename, OriginalLocation: originalPath,
		DeletionTime: deletionTime.UTC(),
	}, nil
}

func normalizeDAVTrashOriginalLocation(value string) (string, error) {
	if len(value) > maxDAVTrashPropertyBytes || !utf8.ValidString(value) || strings.TrimSpace(value) != value || strings.Contains(value, "\\") {
		return "", ErrInvalidResponse
	}
	switch value {
	case "", ".", "/":
		return "/", nil
	}
	absolute := value
	if !strings.HasPrefix(absolute, "/") {
		absolute = "/" + absolute
	}
	canonical, err := NormalizeDAVPath(absolute)
	if err != nil {
		return "", ErrInvalidResponse
	}
	return canonical, nil
}

func parseDAVTrashDeletionTime(value string) (time.Time, error) {
	if value == "" || len(value) > 128 || !utf8.ValidString(value) {
		return time.Time{}, ErrInvalidResponse
	}
	allDigits := true
	for _, character := range value {
		if character < '0' || character > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		seconds, err := strconv.ParseInt(value, 10, 64)
		if err != nil || seconds <= 0 || seconds > maxDAVTrashUnixSeconds || strconv.FormatInt(seconds, 10) != value {
			return time.Time{}, ErrInvalidResponse
		}
		return time.Unix(seconds, 0).UTC(), nil
	}
	// Older/compatible Nextcloud deployments have emitted RFC3339 values;
	// retain that strict, non-whitespace form as a compatibility fallback.
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil || parsed.Unix() <= 0 || parsed.Unix() > maxDAVTrashUnixSeconds {
		return time.Time{}, ErrInvalidResponse
	}
	return parsed.UTC(), nil
}

func validateDAVTrashEntry(entry DAVTrashEntry) error {
	canonicalHref, err := NormalizeDAVPath(entry.Href)
	if err != nil || canonicalHref != entry.Href || entry.Href == "/" ||
		strings.Count(strings.TrimPrefix(entry.Href, "/"), "/") != 0 ||
		strings.Contains(strings.ToLower(entry.Href), "%2f") || strings.Contains(strings.ToLower(entry.Href), "%5c") {
		return ErrInvalidResponse
	}
	if err := validateIdentifier(entry.FileID, 512); err != nil {
		return ErrInvalidResponse
	}
	filename, err := boundedDAVText(entry.Filename, maxDAVTrashPropertyBytes)
	if err != nil || filename == "" || filename != entry.Filename || strings.ContainsAny(filename, "/\\") {
		return ErrInvalidResponse
	}
	if entry.OriginalLocation != "" {
		canonicalOriginal, err := normalizeDAVTrashOriginalLocation(entry.OriginalLocation)
		if err != nil || canonicalOriginal != entry.OriginalLocation {
			return ErrInvalidResponse
		}
	}
	return nil
}

func davStatusIs(value string, expected int) bool {
	fields := strings.Fields(strings.TrimSpace(value))
	return len(fields) >= 2 && strings.HasPrefix(fields[0], "HTTP/") && fields[1] == strconv.Itoa(expected)
}
