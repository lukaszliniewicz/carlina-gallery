package nextcloud

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

// DAVListingTimeout is how long Nextcloud may take for one folder. It reads the
// whole folder from its database before it answers, so this grows with the
// number of files.
const DAVListingTimeout = 5 * time.Minute

const (
	// maxDAVListingBytes protects the memory of the gallery from a server that
	// does not stop. It is enough for some 300,000 files in one folder.
	maxDAVListingBytes = 256 << 20
	// maxDAVPathBytes is what fits into the index of the paths in the database.
	maxDAVPathBytes = 2048
)

var (
	ErrDAVForbidden    = errors.New("Nextcloud DAV object is forbidden")
	ErrDAVNotFound     = errors.New("Nextcloud DAV object was not found")
	ErrDAVPrecondition = errors.New("Nextcloud DAV object changed")
	ErrDAVRange        = errors.New("Nextcloud DAV byte range is not satisfiable")

	errDAVName = errors.New("Nextcloud DAV path is too long or not valid text")
)

// DAVEntry is a bounded projection of one successful DAV response. Path is an
// absolute path relative to the authenticated user's Files root.
type DAVEntry struct {
	Path          string     `json:"path"`
	Name          string     `json:"name"`
	FileID        string     `json:"file_id,omitempty"`
	ETag          string     `json:"etag,omitempty"`
	MediaType     string     `json:"media_type,omitempty"`
	ContentLength *int64     `json:"content_length,omitempty"`
	ModifiedAt    *time.Time `json:"modified_at,omitempty"`
	Permissions   string     `json:"permissions,omitempty"`
	MountType     string     `json:"mount_type,omitempty"`
	IsCollection  bool       `json:"is_collection"`
	// Unreadable: it is there, but Nextcloud could not say anything about it.
	Unreadable bool `json:"-"`
	// BadName: the gallery cannot store its path, so only its name is known.
	BadName bool `json:"-"`
}

// DAVFileRequest binds an original read to the exact facts observed during a
// completed source scan. Range must already be a normalized single byte range.
type DAVFileRequest struct {
	Method        string
	Path          string
	ExpectedETag  string
	ExpectedBytes int64
	Range         string
}

// DAVFileResponse exposes only headers that Carlina may relay. The caller owns
// Body and must close it, including for HEAD responses.
type DAVFileResponse struct {
	StatusCode    int
	Body          io.ReadCloser
	ContentLength int64
	TotalLength   int64
	ContentRange  string
	MediaType     string
	ETag          string
	LastModified  *time.Time
}

type observedDAVReadCloser struct {
	ctx           context.Context
	body          io.ReadCloser
	closeOnce     sync.Once
	mu            sync.Mutex
	readCond      *sync.Cond
	activeReads   int
	closed        bool
	readTime      time.Duration
	expectedBytes int64
	readBytes     int64
	sawEOF        bool
	readErr       error
	closeErr      error
}

func observedDAVBody(ctx context.Context, body io.ReadCloser, expectedBytes int64) io.ReadCloser {
	if body == nil || observability.FromContext(ctx) == nil {
		return body
	}
	observed := &observedDAVReadCloser{ctx: ctx, body: body, expectedBytes: expectedBytes}
	observed.readCond = sync.NewCond(&observed.mu)
	return observed
}

func (body *observedDAVReadCloser) Read(buffer []byte) (int, error) {
	body.mu.Lock()
	tracked := !body.closed
	if tracked {
		body.activeReads++
	}
	body.mu.Unlock()

	started := time.Now()
	count, err := body.body.Read(buffer)
	readTime := time.Since(started)

	if tracked {
		body.mu.Lock()
		body.readTime += readTime
		body.readBytes += int64(count)
		if errors.Is(err, io.EOF) {
			body.sawEOF = true
		} else if err != nil && body.readErr == nil {
			body.readErr = err
		}
		observability.AddBytes(body.ctx, observability.DAVRead, int64(count))
		body.activeReads--
		if body.activeReads == 0 {
			body.readCond.Broadcast()
		}
		body.mu.Unlock()
	}
	return count, err
}

func (body *observedDAVReadCloser) Close() error {
	body.closeOnce.Do(func() {
		body.closeErr = body.body.Close()

		body.mu.Lock()
		for body.activeReads > 0 {
			body.readCond.Wait()
		}
		body.closed = true
		readTime := body.readTime
		outcome := observability.OK
		switch {
		case body.readErr != nil:
			if body.ctx.Err() != nil {
				outcome = observability.OutcomeForError(body.ctx.Err())
			} else {
				outcome = observability.OutcomeForError(body.readErr)
			}
		case body.closeErr != nil:
			if body.ctx.Err() != nil {
				outcome = observability.OutcomeForError(body.ctx.Err())
			} else {
				outcome = observability.OutcomeForError(body.closeErr)
			}
		case body.sawEOF || (body.expectedBytes > 0 && body.readBytes == body.expectedBytes):
			outcome = observability.OK
		case body.ctx.Err() != nil:
			outcome = observability.OutcomeForError(body.ctx.Err())
		default:
			outcome = observability.Deferred
		}
		body.mu.Unlock()

		observability.ObserveDuration(body.ctx, observability.DAVRead, readTime, outcome)
	})
	return body.closeErr
}

// NormalizeDAVPath checks a path relative to the Files root of a user and drops
// the slash at its end. Names stay as they are, byte for byte: a space at the
// end or another way to write an accent makes another file.
func NormalizeDAVPath(value string) (string, error) {
	if len(value) > maxDAVPathBytes || !utf8.ValidString(value) || !strings.HasPrefix(value, "/") ||
		strings.ContainsRune(value, 0) {
		return "", errDAVName
	}
	if value == "/" {
		return value, nil
	}
	value = strings.TrimSuffix(value, "/")
	for _, segment := range strings.Split(value[1:], "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", fmt.Errorf("DAV path contains an invalid segment")
		}
	}
	return value, nil
}

const davListingPropfindBody = `<?xml version="1.0" encoding="UTF-8"?>
<d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns" xmlns:nc="http://nextcloud.org/ns">
  <d:prop>
    <d:resourcetype/><d:getetag/><d:getcontentlength/><d:getcontenttype/><d:getlastmodified/>
    <oc:fileid/><oc:permissions/><nc:mount-type/>
  </d:prop>
</d:propfind>`

// StatDAVDirectory describes a folder without what is in it.
func (client *Client) StatDAVDirectory(ctx context.Context, userID, loginName string, password []byte,
	directory string) (DAVEntry, error) {
	entry, err := client.StatDAVEntry(ctx, userID, loginName, password, directory)
	if err == nil && !entry.IsCollection {
		return DAVEntry{}, ErrInvalidResponse
	}
	return entry, err
}

// StatDAVEntry describes a file or folder.
func (client *Client) StatDAVEntry(ctx context.Context, userID, loginName string, password []byte, path string) (DAVEntry, error) {
	entries, err := client.propfind(ctx, client.endpoint("remote.php", "dav", "files", userID), userID, loginName, password, path, "0")
	if err != nil {
		return DAVEntry{}, err
	}
	return entries[0], nil
}

// ListDAVDirectory lists a folder of any size: the folder itself first, then
// what is directly in it. An answer that is not about this folder is an error,
// because what is missing in a listing would count as deleted.
func (client *Client) ListDAVDirectory(ctx context.Context, userID, loginName string, password []byte,
	directory string) ([]DAVEntry, error) {
	return client.listDAV(ctx, client.endpoint("remote.php", "dav", "files", userID), userID, loginName, password, directory)
}

func (client *Client) listDAV(ctx context.Context, davRoot *url.URL, userID, loginName string, password []byte, directory string) ([]DAVEntry, error) {
	entries, err := client.propfind(ctx, davRoot, userID, loginName, password, directory, "1")
	if err == nil && !entries[0].IsCollection {
		return nil, ErrInvalidResponse
	}
	return entries, err
}

func (client *Client) propfind(ctx context.Context, davRoot *url.URL, userID, loginName string, password []byte,
	directory, depth string) (entries []DAVEntry, resultErr error) {
	ctx, finish := observability.Start(ctx, observability.DAVList)
	defer func() { finish(observability.OutcomeForError(resultErr)) }()

	if err := validateIdentifier(userID, 512); err != nil || validateIdentifier(loginName, 512) != nil ||
		len(password) < 16 || len(password) > 4096 {
		return nil, ErrInvalidResponse
	}
	directory, err := NormalizeDAVPath(directory)
	if err != nil {
		return nil, ErrInvalidResponse
	}
	request, err := http.NewRequestWithContext(ctx, "PROPFIND", davPathURL(davRoot, directory).String(),
		strings.NewReader(davListingPropfindBody))
	if err != nil {
		return nil, fmt.Errorf("create Nextcloud DAV listing request: %w", err)
	}
	request.Header.Set("Content-Type", "application/xml; charset=utf-8")
	request.Header.Set("Depth", depth)
	client.setAuthenticatedHeaders(request, loginName, password)
	response, err := client.listingClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("list Nextcloud DAV directory: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusMultiStatus {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxDAVResponseBytes))
		switch response.StatusCode {
		case http.StatusUnauthorized:
			return nil, ErrUnauthorized
		case http.StatusForbidden:
			return nil, ErrDAVForbidden
		case http.StatusNotFound:
			return nil, ErrDAVNotFound
		}
		return nil, fmt.Errorf("list Nextcloud DAV directory: unexpected HTTP status %d", response.StatusCode)
	}
	entries, err = client.parseDAVListing(io.LimitReader(response.Body, maxDAVListingBytes), davRoot, directory)
	if err != nil {
		return nil, fmt.Errorf("parse Nextcloud DAV listing: %w", err)
	}
	return entries, nil
}

// OpenDAVFile opens one immutable, scan-pinned original through the configured
// Nextcloud endpoint. It refuses changed ETags, changed byte lengths, multipart
// ranges, redirects outside the configured server path, and unbounded bodies.
func (client *Client) OpenDAVFile(ctx context.Context, userID, loginName string, password []byte,
	input DAVFileRequest) (result DAVFileResponse, resultErr error) {
	if err := validateIdentifier(userID, 512); err != nil || validateIdentifier(loginName, 512) != nil ||
		len(password) < 16 || len(password) > 4096 {
		return DAVFileResponse{}, ErrInvalidResponse
	}
	if input.Method != http.MethodGet && input.Method != http.MethodHead {
		return DAVFileResponse{}, ErrInvalidResponse
	}
	canonicalPath, err := NormalizeDAVPath(input.Path)
	if err != nil || input.ExpectedBytes < 1 {
		return DAVFileResponse{}, ErrInvalidResponse
	}
	etag, err := boundedDAVText(input.ExpectedETag, 1024)
	if err != nil || !validStrongDAVETag(etag) {
		return DAVFileResponse{}, ErrInvalidResponse
	}
	if input.Range != "" && (!strings.HasPrefix(input.Range, "bytes=") || len(input.Range) > 128 ||
		strings.ContainsAny(input.Range, "\r\n,")) {
		return DAVFileResponse{}, ErrInvalidResponse
	}

	davRoot := client.endpoint("remote.php", "dav", "files", userID)
	target := *davRoot
	target.Path = strings.TrimSuffix(davRoot.Path, "/") + canonicalPath
	target.RawPath = ""
	request, err := http.NewRequestWithContext(ctx, input.Method, target.String(), http.NoBody)
	if err != nil {
		return DAVFileResponse{}, fmt.Errorf("create Nextcloud DAV original request: %w", err)
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("If-Match", etag)
	if input.Range != "" {
		request.Header.Set("Range", input.Range)
	}
	// Metadata requests use the short client timeout. Original delivery is
	// bounded by the caller's context so a valid large file is not cut off by
	// the PROPFIND/OCS timeout.
	streamClient := *client.httpClient
	streamClient.Timeout = 0
	requestContext, finishHeaders := observability.Start(ctx, observability.SourceFetchHeaders)
	defer func() { finishHeaders(observability.OutcomeForError(resultErr)) }()
	response, err := streamClient.Do(request.WithContext(requestContext))
	if err != nil {
		return DAVFileResponse{}, fmt.Errorf("read Nextcloud DAV original: %w", err)
	}
	closeError := func(target error) (DAVFileResponse, error) {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxDAVResponseBytes))
		_ = response.Body.Close()
		return DAVFileResponse{}, target
	}
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return closeError(ErrUnauthorized)
	case http.StatusForbidden:
		return closeError(ErrDAVForbidden)
	case http.StatusNotFound:
		return closeError(ErrDAVNotFound)
	case http.StatusPreconditionFailed:
		return closeError(ErrDAVPrecondition)
	case http.StatusRequestedRangeNotSatisfiable:
		return closeError(ErrDAVRange)
	case http.StatusOK, http.StatusPartialContent:
	default:
		return closeError(fmt.Errorf("read Nextcloud DAV original: unexpected HTTP status %d", response.StatusCode))
	}

	responseETag, err := boundedDAVText(response.Header.Get("ETag"), 1024)
	if err != nil || responseETag != etag {
		return closeError(ErrDAVPrecondition)
	}
	if response.ContentLength < 0 {
		return closeError(ErrInvalidResponse)
	}
	contentRange := strings.TrimSpace(response.Header.Get("Content-Range"))
	var totalLength int64
	if response.StatusCode == http.StatusPartialContent {
		start, end, total, parseErr := parseDAVContentRange(contentRange)
		if parseErr != nil || end-start+1 != response.ContentLength {
			return closeError(ErrInvalidResponse)
		}
		totalLength = total
	} else {
		if contentRange != "" || response.ContentLength != input.ExpectedBytes {
			return closeError(ErrDAVPrecondition)
		}
		totalLength = response.ContentLength
	}
	if totalLength != input.ExpectedBytes {
		return closeError(ErrDAVPrecondition)
	}
	mediaType := ""
	if rawType := strings.TrimSpace(response.Header.Get("Content-Type")); rawType != "" {
		parsedType, _, parseErr := mime.ParseMediaType(strings.ToLower(rawType))
		if parseErr != nil || len(parsedType) > 255 {
			return closeError(ErrInvalidResponse)
		}
		if strings.HasPrefix(parsedType, "image/") {
			mediaType = parsedType
		}
	}
	var modifiedAt *time.Time
	if rawModified := strings.TrimSpace(response.Header.Get("Last-Modified")); rawModified != "" {
		parsedModified, parseErr := http.ParseTime(rawModified)
		if parseErr != nil {
			return closeError(ErrInvalidResponse)
		}
		parsedModified = parsedModified.UTC()
		modifiedAt = &parsedModified
	}
	responseBody := response.Body
	if input.Method == http.MethodGet {
		responseBody = observedDAVBody(requestContext, response.Body, response.ContentLength)
	}
	return DAVFileResponse{
		StatusCode: response.StatusCode, Body: responseBody, ContentLength: response.ContentLength,
		TotalLength: totalLength, ContentRange: contentRange, MediaType: mediaType,
		ETag: responseETag, LastModified: modifiedAt,
	}, nil
}

func parseDAVContentRange(value string) (int64, int64, int64, error) {
	if !strings.HasPrefix(value, "bytes ") || strings.Contains(value, ",") {
		return 0, 0, 0, ErrInvalidResponse
	}
	rangeAndTotal := strings.Split(strings.TrimPrefix(value, "bytes "), "/")
	if len(rangeAndTotal) != 2 {
		return 0, 0, 0, ErrInvalidResponse
	}
	bounds := strings.Split(rangeAndTotal[0], "-")
	if len(bounds) != 2 {
		return 0, 0, 0, ErrInvalidResponse
	}
	start, startErr := parseDAVDecimal(bounds[0])
	end, endErr := parseDAVDecimal(bounds[1])
	total, totalErr := parseDAVDecimal(rangeAndTotal[1])
	if startErr != nil || endErr != nil || totalErr != nil || start < 0 || end < start || total < 1 || end >= total {
		return 0, 0, 0, ErrInvalidResponse
	}
	return start, end, total, nil
}

func parseDAVDecimal(value string) (int64, error) {
	if value == "" {
		return 0, ErrInvalidResponse
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return 0, ErrInvalidResponse
		}
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, ErrInvalidResponse
	}
	return parsed, nil
}

func validStrongDAVETag(value string) bool {
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return false
	}
	for index := 1; index < len(value)-1; index++ {
		character := value[index]
		if character == '"' || character < 0x21 || character == 0x7f {
			return false
		}
	}
	return true
}

type davResponse struct {
	Href      string        `xml:"href"`
	Propstats []davPropstat `xml:"propstat"`
}

type davPropstat struct {
	Status string      `xml:"status"`
	Prop   davProperty `xml:"prop"`
}

type davProperty struct {
	ResourceType  *davResourceType `xml:"resourcetype"`
	ETag          string           `xml:"getetag"`
	ContentLength string           `xml:"getcontentlength"`
	ContentType   string           `xml:"getcontenttype"`
	LastModified  string           `xml:"getlastmodified"`
	FileID        string           `xml:"fileid"`
	Permissions   string           `xml:"permissions"`
	MountType     string           `xml:"mount-type"`
}

type davResourceType struct {
	Collection *struct{} `xml:"collection"`
}

// parseDAVListing reads a listing while it arrives. A listing that ends early is
// an error, because what is missing in it would count as deleted.
func (client *Client) parseDAVListing(document io.Reader, davRoot *url.URL, directory string) ([]DAVEntry, error) {
	decoder := xml.NewDecoder(document)
	var root *xml.StartElement
	entries := make([]DAVEntry, 1, 256) // the first is for the folder itself
	seen := make(map[string]struct{})
	for {
		token, err := decoder.Token()
		if err != nil {
			return nil, davReadError(err)
		}
		switch item := token.(type) {
		case xml.StartElement:
			if root == nil {
				if item.Name != (xml.Name{Space: "DAV:", Local: "multistatus"}) {
					return nil, ErrInvalidResponse
				}
				root = &item
				continue
			}
			if item.Name != (xml.Name{Space: "DAV:", Local: "response"}) {
				if err := decoder.Skip(); err != nil {
					return nil, davReadError(err)
				}
				continue
			}
			var response davResponse
			if err := decoder.DecodeElement(&response, &item); err != nil {
				return nil, davReadError(err)
			}
			entry, err := client.davEntry(response, davRoot, directory)
			if err != nil {
				return nil, err
			}
			if entry.BadName {
				entries = append(entries, entry)
				continue
			}
			if _, duplicate := seen[entry.Path]; duplicate {
				continue
			}
			seen[entry.Path] = struct{}{}
			if entry.Path == directory {
				entries[0] = entry
			} else {
				entries = append(entries, entry)
			}
		case xml.EndElement:
			if entries[0].Path == "" {
				return nil, ErrInvalidResponse
			}
			return entries, nil
		}
	}
}

// davReadError tells a connection that broke from an answer that is no listing.
func davReadError(err error) error {
	var syntax *xml.SyntaxError
	if errors.As(err, &syntax) || errors.Is(err, io.EOF) {
		return ErrInvalidResponse
	}
	return err
}

func (client *Client) davEntry(response davResponse, davRoot *url.URL, directory string) (DAVEntry, error) {
	entry := DAVEntry{Unreadable: true}
	for _, propstat := range response.Propstats {
		if strings.Contains(propstat.Status, " 200 ") {
			// Without its type, a folder would look like a file.
			entry.Unreadable = entry.Unreadable && propstat.Prop.ResourceType == nil
			mergeDAVProperty(&entry, propstat.Prop)
		}
	}
	entryPath, err := client.resolveDAVHref(response.Href, davRoot, directory)
	if errors.Is(err, errDAVName) {
		name, _ := url.PathUnescape(path.Base(strings.TrimSpace(response.Href)))
		return DAVEntry{Name: name, FileID: entry.FileID, BadName: true}, nil
	}
	if err != nil {
		return DAVEntry{}, err
	}
	entry.Path, entry.Name = entryPath, path.Base(entryPath)
	return entry, nil
}

// resolveDAVHref gives the path of an entry in an answer about requestedPath. That is the
// path itself or one directly in it, or any if requestedPath is empty.
func (client *Client) resolveDAVHref(rawHref string, davRoot *url.URL, requestedPath string) (string, error) {
	rawHref = strings.TrimSpace(rawHref)
	if rawHref == "" {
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
	if strings.Contains(escaped, "%2f") {
		return "", ErrInvalidResponse
	}
	decodedPath := parsed.Path
	rootPath := strings.TrimSuffix(davRoot.Path, "/")
	if decodedPath != rootPath && !strings.HasPrefix(decodedPath, rootPath+"/") {
		return "", ErrUnexpectedServer
	}
	relative := strings.TrimPrefix(decodedPath, rootPath)
	if relative == "" {
		relative = "/"
	}
	canonical, err := NormalizeDAVPath(relative)
	if errors.Is(err, errDAVName) {
		parent := relative[:strings.LastIndex(strings.TrimSuffix(relative, "/"), "/")+1]
		if requestedPath == "" || parent == strings.TrimSuffix(requestedPath, "/")+"/" {
			return "", err
		}
	}
	if err != nil {
		return "", ErrInvalidResponse
	}
	if requestedPath != "" && canonical != requestedPath {
		prefix := requestedPath
		if prefix != "/" {
			prefix += "/"
		}
		child := strings.TrimPrefix(canonical, prefix)
		if child == canonical || child == "" || strings.Contains(child, "/") {
			return "", ErrInvalidResponse
		}
	}
	return canonical, nil
}

// mergeDAVProperty takes over what Nextcloud says about a file and leaves out
// what makes no sense, so that one odd file does not spoil the whole folder.
func mergeDAVProperty(entry *DAVEntry, property davProperty) {
	entry.IsCollection = entry.IsCollection || property.ResourceType != nil && property.ResourceType.Collection != nil
	for _, text := range []struct {
		target  *string
		value   string
		maximum int
	}{
		{&entry.FileID, property.FileID, 512},
		{&entry.ETag, property.ETag, 1024},
		{&entry.Permissions, property.Permissions, 256},
		{&entry.MountType, property.MountType, 128},
	} {
		if value, err := boundedDAVText(text.value, text.maximum); err == nil && value != "" {
			*text.target = value
		}
	}
	mediaType, _, err := mime.ParseMediaType(strings.ToLower(strings.TrimSpace(property.ContentType)))
	if err == nil && len(mediaType) <= 255 && strings.Contains(mediaType, "/") {
		entry.MediaType = mediaType
	}
	if length, err := strconv.ParseInt(strings.TrimSpace(property.ContentLength), 10, 64); err == nil && length >= 0 {
		entry.ContentLength = &length
	}
	if modified, err := http.ParseTime(strings.TrimSpace(property.LastModified)); err == nil {
		modified = modified.UTC()
		entry.ModifiedAt = &modified
	}
}

func boundedDAVText(value string, maximum int) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if !utf8.ValidString(value) || len(value) > maximum {
		return "", ErrInvalidResponse
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return "", ErrInvalidResponse
		}
	}
	return value, nil
}
