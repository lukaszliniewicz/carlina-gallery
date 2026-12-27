package nextcloud

import (
	"bytes"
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
	"golang.org/x/text/unicode/norm"
)

// MaxDAVDirectoryEntries is the maximum number of raw WebDAV responses that
// may be retained for one directory listing, including responses that do not
// project to a supported source object.
const MaxDAVDirectoryEntries = 50000

const (
	maxDAVListingBytes   = 16 << 20
	maxDAVListingEntries = 20000
	maxDAVPathBytes      = 4096
	maxDAVPageEntries    = 1000
	maxDAVPaginatedBytes = 64 << 20
	maxDAVPaginatedRows  = MaxDAVDirectoryEntries
	maxDAVPageRequests   = 50
)

var (
	ErrDAVForbidden             = errors.New("Nextcloud DAV object is forbidden")
	ErrDAVNotFound              = errors.New("Nextcloud DAV object was not found")
	ErrDAVPrecondition          = errors.New("Nextcloud DAV object changed")
	ErrDAVRange                 = errors.New("Nextcloud DAV byte range is not satisfiable")
	errDAVListingOverflow       = errors.New("Nextcloud DAV listing exceeds the unpaged response bound")
	errDAVPaginationUnavailable = errors.New("Nextcloud DAV pagination is unavailable")
)

// DAVEntry is a bounded projection of one successful DAV response. Path is a
// canonical absolute path relative to the authenticated user's Files root.
type DAVEntry struct {
	Path          string     `json:"path"`
	Name          string     `json:"name"`
	FileID        string     `json:"file_id,omitempty"`
	ETag          string     `json:"etag,omitempty"`
	MediaType     string     `json:"media_type,omitempty"`
	ContentLength *int64     `json:"content_length,omitempty"`
	ModifiedAt    *time.Time `json:"modified_at,omitempty"`
	Permissions   string     `json:"permissions,omitempty"`
	OwnerID       string     `json:"owner_id,omitempty"`
	MountType     string     `json:"mount_type,omitempty"`
	Encrypted     *bool      `json:"encrypted,omitempty"`
	IsCollection  bool       `json:"is_collection"`
}

// DAVFileRequest binds an original read to the exact facts observed during a
// completed source scan. Range must already be a normalized single byte range.
type DAVFileRequest struct {
	Method        string
	Path          string
	ExpectedETag  string
	ExpectedBytes int64
	Range         string
	IfRange       string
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

// NormalizeDAVPath validates and canonicalizes a user-relative WebDAV path.
// It intentionally rejects dot segments, empty segments, backslashes, and
// control characters instead of silently changing their meaning.
func NormalizeDAVPath(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > maxDAVPathBytes || !utf8.ValidString(value) || !strings.HasPrefix(value, "/") {
		return "", fmt.Errorf("DAV path must be an absolute valid Unicode path of at most %d bytes", maxDAVPathBytes)
	}
	if strings.Contains(value, "\\") || strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("DAV path contains a forbidden character")
	}
	if value != "/" {
		value = strings.TrimSuffix(value, "/")
	}
	segments := strings.Split(strings.TrimPrefix(value, "/"), "/")
	if value == "/" {
		segments = nil
	}
	for index, segment := range segments {
		if segment == "" || segment == "." || segment == ".." {
			return "", fmt.Errorf("DAV path contains an invalid segment")
		}
		for _, character := range segment {
			if unicode.IsControl(character) {
				return "", fmt.Errorf("DAV path contains a control character")
			}
		}
		segments[index] = norm.NFC.String(segment)
	}
	canonical := "/" + strings.Join(segments, "/")
	if len(canonical) > maxDAVPathBytes {
		return "", fmt.Errorf("normalized DAV path exceeds %d bytes", maxDAVPathBytes)
	}
	return canonical, nil
}

// ListDAVDirectory performs a cheap Depth-1 PROPFIND against the pinned
// server. It retries an unpaged size or response-count overflow with
// Nextcloud's bounded pagination protocol only on supported server versions.
// It never follows a response href outside the authenticated user's DAV root.
func (client *Client) ListDAVDirectory(ctx context.Context, userID, loginName string, password []byte,
	directory string) (entries []DAVEntry, resultErr error) {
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
	davRoot := client.endpoint("remote.php", "dav", "files", userID)
	target := *davRoot
	target.Path = strings.TrimSuffix(davRoot.Path, "/") + directory
	target.RawPath = ""
	entries, err = client.listDAVDirectoryUnpaged(ctx, &target, davRoot, loginName, password, directory)
	if !errors.Is(err, errDAVListingOverflow) {
		return entries, err
	}

	capabilities, err := client.capabilities(ctx, loginName, password)
	if err != nil {
		return nil, err
	}
	if !supportsDAVPagination(capabilities) {
		return nil, errDAVPaginationUnavailable
	}
	return client.listDAVDirectoryPaginated(ctx, &target, davRoot, loginName, password, directory)
}

const davListingPropfindBody = `<?xml version="1.0" encoding="UTF-8"?>
<d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns" xmlns:nc="http://nextcloud.org/ns">
  <d:prop>
    <d:resourcetype/><d:getetag/><d:getcontentlength/><d:getcontenttype/><d:getlastmodified/>
    <oc:fileid/><oc:permissions/><oc:owner-id/><nc:mount-type/><nc:is-encrypted/>
  </d:prop>
</d:propfind>`

func (client *Client) listDAVDirectoryUnpaged(ctx context.Context, target, davRoot *url.URL,
	loginName string, password []byte, directory string) ([]DAVEntry, error) {
	request, err := client.newDAVListingRequest(ctx, target, loginName, password, nil)
	if err != nil {
		return nil, err
	}
	response, err := client.httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("list Nextcloud DAV directory: %w", err)
	}
	document, err := readDAVListingResponse(response, maxDAVListingBytes)
	if err != nil {
		return nil, err
	}
	listing, err := client.parseDAVListingDocument(document, davRoot, directory, maxDAVListingEntries, true)
	if err != nil {
		return nil, fmt.Errorf("parse Nextcloud DAV listing: %w", err)
	}
	return listing.Entries, nil
}

type davPaginationRequest struct {
	offset int
	token  string
}

func (client *Client) newDAVListingRequest(ctx context.Context, target *url.URL, loginName string, password []byte,
	pagination *davPaginationRequest) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, "PROPFIND", target.String(), strings.NewReader(davListingPropfindBody))
	if err != nil {
		return nil, fmt.Errorf("create Nextcloud DAV listing request: %w", err)
	}
	request.Header.Set("Content-Type", "application/xml; charset=utf-8")
	request.Header.Set("Depth", "1")
	if pagination != nil {
		request.Header.Set("X-NC-Paginate", "true")
		request.Header.Set("X-NC-Paginate-Count", strconv.Itoa(maxDAVPageEntries))
		if pagination.token != "" {
			request.Header.Set("X-NC-Paginate-Token", pagination.token)
			request.Header.Set("X-NC-Paginate-Offset", strconv.Itoa(pagination.offset))
		}
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	return request, nil
}

func readDAVListingResponse(response *http.Response, maximum int) ([]byte, error) {
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxDAVResponseBytes))
		return nil, ErrUnauthorized
	}
	if response.StatusCode == http.StatusForbidden {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxDAVResponseBytes))
		return nil, ErrDAVForbidden
	}
	if response.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxDAVResponseBytes))
		return nil, ErrDAVNotFound
	}
	if response.StatusCode != http.StatusMultiStatus {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxDAVResponseBytes))
		return nil, fmt.Errorf("list Nextcloud DAV directory: unexpected HTTP status %d", response.StatusCode)
	}
	document, err := io.ReadAll(io.LimitReader(response.Body, int64(maximum)+1))
	if err != nil {
		return nil, fmt.Errorf("read Nextcloud DAV listing: %w", err)
	}
	if len(document) > maximum {
		return nil, errDAVListingOverflow
	}
	return document, nil
}

func supportsDAVPagination(capabilities map[string]any) bool {
	version, ok := capabilities["version"].(map[string]any)
	if !ok {
		return false
	}
	major, majorOK := version["major"].(int)
	minor, minorOK := version["minor"].(int)
	micro, microOK := version["micro"].(int)
	if !majorOK || !minorOK || !microOK || major < 1 || minor < 0 || micro < 0 {
		return false
	}
	switch major {
	case 31:
		return minor > 0 || micro >= 11
	case 32:
		return minor > 0 || micro >= 2
	default:
		return major >= 33
	}
}

func (client *Client) listDAVDirectoryPaginated(ctx context.Context, target, davRoot *url.URL,
	loginName string, password []byte, directory string) ([]DAVEntry, error) {
	entries := make([]DAVEntry, 0)
	seen := make(map[string]struct{})
	var firstToken string
	var total int
	var aggregateBytes int64
	var aggregateRows int
	rootSeen, rootCollection := false, false
	offset := 0
	for requestCount := 0; offset < total || requestCount == 0; requestCount++ {
		if requestCount >= maxDAVPageRequests {
			return nil, ErrInvalidResponse
		}
		pagination := &davPaginationRequest{offset: offset}
		if requestCount > 0 {
			pagination.token = firstToken
		}
		request, err := client.newDAVListingRequest(ctx, target, loginName, password, pagination)
		if err != nil {
			return nil, err
		}
		response, err := client.httpClient.Do(request)
		if err != nil {
			return nil, fmt.Errorf("list Nextcloud DAV directory: %w", err)
		}
		document, err := readDAVListingResponse(response, maxDAVListingBytes)
		if err != nil {
			return nil, err
		}
		if int64(len(document)) > maxDAVPaginatedBytes-aggregateBytes {
			return nil, ErrInvalidResponse
		}
		aggregateBytes += int64(len(document))

		pageTotal, pageToken, err := validateDAVPaginationHeaders(response.Header, requestCount == 0, firstToken, total)
		if err != nil {
			return nil, err
		}
		if requestCount == 0 {
			firstToken, total = pageToken, pageTotal
		}
		expected := min(maxDAVPageEntries, total-offset)
		listing, err := client.parseDAVListingDocument(document, davRoot, directory, expected, false)
		if err != nil {
			return nil, fmt.Errorf("parse Nextcloud DAV listing page: %w", err)
		}
		if listing.RawCount != expected || listing.RawCount < 1 || listing.RawCount > maxDAVPaginatedRows-aggregateRows {
			return nil, ErrInvalidResponse
		}
		aggregateRows += listing.RawCount
		for _, canonicalPath := range listing.Paths {
			if _, duplicate := seen[canonicalPath]; duplicate {
				return nil, ErrInvalidResponse
			}
			seen[canonicalPath] = struct{}{}
			if canonicalPath == directory {
				rootSeen = true
			}
		}
		for _, entry := range listing.Entries {
			if entry.Path == directory && entry.IsCollection {
				rootCollection = true
			}
			entries = append(entries, entry)
		}
		offset += listing.RawCount
	}
	if aggregateRows != total || !rootSeen || !rootCollection {
		return nil, ErrInvalidResponse
	}
	return entries, nil
}

func validateDAVPaginationHeaders(headers http.Header, firstPage bool, firstToken string, firstTotal int) (int, string, error) {
	paginateValues := headers.Values("X-NC-Paginate")
	if len(paginateValues) != 1 || !strings.EqualFold(strings.TrimSpace(paginateValues[0]), "true") {
		return 0, "", ErrInvalidResponse
	}
	totalValues := headers.Values("X-NC-Paginate-Total")
	tokenValues := headers.Values("X-NC-Paginate-Token")
	if firstPage {
		if len(totalValues) != 1 || len(tokenValues) != 1 {
			return 0, "", ErrInvalidResponse
		}
		total, err := parseDAVPaginationTotal(totalValues[0])
		if err != nil || !validDAVPaginationToken(tokenValues[0]) {
			return 0, "", ErrInvalidResponse
		}
		return total, tokenValues[0], nil
	}
	if len(totalValues) > 1 || len(tokenValues) > 1 {
		return 0, "", ErrInvalidResponse
	}
	if len(totalValues) == 1 {
		total, err := parseDAVPaginationTotal(totalValues[0])
		if err != nil || total != firstTotal {
			return 0, "", ErrInvalidResponse
		}
	}
	if len(tokenValues) == 1 && (!validDAVPaginationToken(tokenValues[0]) || tokenValues[0] != firstToken) {
		return 0, "", ErrInvalidResponse
	}
	return firstTotal, firstToken, nil
}

func parseDAVPaginationTotal(value string) (int, error) {
	if value == "" || len(value) > 5 {
		return 0, ErrInvalidResponse
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return 0, ErrInvalidResponse
		}
	}
	total, err := strconv.Atoi(value)
	if err != nil || total < 1 || total > maxDAVPaginatedRows {
		return 0, ErrInvalidResponse
	}
	return total, nil
}

func validDAVPaginationToken(value string) bool {
	if len(value) != 32 {
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		if !((character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || character == '+' || character == '/') {
			return false
		}
	}
	return true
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
	if input.IfRange != "" && (len(input.IfRange) > 1024 || strings.ContainsAny(input.IfRange, "\r\n")) {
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
	if input.IfRange != "" {
		request.Header.Set("If-Range", input.IfRange)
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
	ResourceType  davResourceType `xml:"resourcetype"`
	ETag          string          `xml:"getetag"`
	ContentLength string          `xml:"getcontentlength"`
	ContentType   string          `xml:"getcontenttype"`
	LastModified  string          `xml:"getlastmodified"`
	FileID        string          `xml:"fileid"`
	Permissions   string          `xml:"permissions"`
	OwnerID       string          `xml:"owner-id"`
	MountType     string          `xml:"mount-type"`
	Encrypted     string          `xml:"is-encrypted"`
}

type davResourceType struct {
	Collection *struct{} `xml:"collection"`
}

func (client *Client) parseDAVListing(document []byte, davRoot *url.URL, requestedPath string) ([]DAVEntry, error) {
	listing, err := client.parseDAVListingDocument(document, davRoot, requestedPath, maxDAVListingEntries, true)
	if err != nil {
		return nil, err
	}
	return listing.Entries, nil
}

type davParsedListing struct {
	Entries  []DAVEntry
	Paths    []string
	RawCount int
}

func (client *Client) parseDAVListingDocument(document []byte, davRoot *url.URL, requestedPath string,
	retainLimit int, overflowIsSentinel bool) (davParsedListing, error) {
	var result davParsedListing
	if retainLimit < 1 {
		return result, ErrInvalidResponse
	}
	decoder := xml.NewDecoder(bytes.NewReader(document))
	decoder.Strict = true
	root, err := davMultistatusStart(decoder)
	if err != nil {
		return result, ErrInvalidResponse
	}
	initialCapacity := min(retainLimit, 256)
	seen := make(map[string]struct{}, initialCapacity)
	result.Entries = make([]DAVEntry, 0, initialCapacity)
	result.Paths = make([]string, 0, initialCapacity)
	hasSuccessfulResponse := false
	for {
		token, err := decoder.Token()
		if err != nil {
			return davParsedListing{}, ErrInvalidResponse
		}
		switch item := token.(type) {
		case xml.StartElement:
			if item.Name.Space == "DAV:" && item.Name.Local == "response" {
				var response davResponse
				if err := decoder.DecodeElement(&response, &item); err != nil {
					return davParsedListing{}, ErrInvalidResponse
				}
				result.RawCount++
				entryPath, err := client.resolveDAVHref(response.Href, davRoot, requestedPath)
				if err != nil {
					return davParsedListing{}, err
				}
				if _, duplicate := seen[entryPath]; duplicate {
					return davParsedListing{}, ErrInvalidResponse
				}
				seen[entryPath] = struct{}{}
				if result.RawCount <= retainLimit {
					result.Paths = append(result.Paths, entryPath)
				}
				entry := DAVEntry{Path: entryPath, Name: path.Base(entryPath)}
				if entryPath == "/" {
					entry.Name = "/"
				}
				hasSuccess := false
				for _, propstat := range response.Propstats {
					if !strings.Contains(propstat.Status, " 200 ") {
						continue
					}
					hasSuccess = true
					if err := mergeDAVProperty(&entry, propstat.Prop); err != nil {
						return davParsedListing{}, err
					}
				}
				if hasSuccess && result.RawCount <= retainLimit {
					result.Entries = append(result.Entries, entry)
				}
				if hasSuccess {
					hasSuccessfulResponse = true
				}
				continue
			}
			if err := skipDAVXMLElement(decoder); err != nil {
				return davParsedListing{}, ErrInvalidResponse
			}
		case xml.EndElement:
			if item.Name != root.Name {
				return davParsedListing{}, ErrInvalidResponse
			}
			if err := validateDAVXMLTail(decoder); err != nil {
				return davParsedListing{}, ErrInvalidResponse
			}
			if result.RawCount == 0 || (overflowIsSentinel && !hasSuccessfulResponse) {
				return davParsedListing{}, ErrInvalidResponse
			}
			if result.RawCount > retainLimit {
				if overflowIsSentinel {
					return davParsedListing{}, errDAVListingOverflow
				}
				return davParsedListing{}, ErrInvalidResponse
			}
			return result, nil
		case xml.CharData:
			if !davXMLWhitespace(item) {
				return davParsedListing{}, ErrInvalidResponse
			}
		case xml.Comment, xml.ProcInst:
			// Comments and processing instructions are harmless within DAV XML.
		case xml.Directive:
			return davParsedListing{}, ErrInvalidResponse
		default:
			return davParsedListing{}, ErrInvalidResponse
		}
	}
}

func davMultistatusStart(decoder *xml.Decoder) (xml.StartElement, error) {
	for {
		token, err := decoder.Token()
		if err != nil {
			return xml.StartElement{}, ErrInvalidResponse
		}
		switch item := token.(type) {
		case xml.StartElement:
			if item.Name.Space != "DAV:" || item.Name.Local != "multistatus" {
				return xml.StartElement{}, ErrInvalidResponse
			}
			return item, nil
		case xml.CharData:
			if !davXMLWhitespace(item) {
				return xml.StartElement{}, ErrInvalidResponse
			}
		case xml.Comment, xml.ProcInst, xml.Directive:
			// XML preamble comments, declarations, and directives precede the DAV root.
		default:
			return xml.StartElement{}, ErrInvalidResponse
		}
	}
}

func skipDAVXMLElement(decoder *xml.Decoder) error {
	depth := 1
	for depth > 0 {
		token, err := decoder.Token()
		if err != nil {
			return ErrInvalidResponse
		}
		switch token.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		}
	}
	return nil
}

func validateDAVXMLTail(decoder *xml.Decoder) error {
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return ErrInvalidResponse
		}
		switch item := token.(type) {
		case xml.CharData:
			if !davXMLWhitespace(item) {
				return ErrInvalidResponse
			}
		case xml.Comment:
			// XML comments after the document element are permitted.
		default:
			return ErrInvalidResponse
		}
	}
}

func davXMLWhitespace(value []byte) bool {
	for _, character := range value {
		if character != ' ' && character != '\t' && character != '\r' && character != '\n' {
			return false
		}
	}
	return true
}

func (client *Client) resolveDAVHref(rawHref string, davRoot *url.URL, requestedPath string) (string, error) {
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
	if err != nil {
		return "", ErrInvalidResponse
	}
	if canonical != requestedPath {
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

func mergeDAVProperty(entry *DAVEntry, property davProperty) error {
	entry.IsCollection = entry.IsCollection || property.ResourceType.Collection != nil
	if value, err := boundedDAVText(property.FileID, 512); err != nil {
		return err
	} else if value != "" {
		entry.FileID = value
	}
	if value, err := boundedDAVText(property.ETag, 1024); err != nil {
		return err
	} else if value != "" {
		entry.ETag = value
	}
	if value := strings.TrimSpace(property.ContentType); value != "" {
		mediaType, _, err := mime.ParseMediaType(strings.ToLower(value))
		if err != nil || len(mediaType) > 255 || !strings.Contains(mediaType, "/") {
			return ErrInvalidResponse
		}
		entry.MediaType = mediaType
	}
	if value := strings.TrimSpace(property.ContentLength); value != "" {
		length, err := strconv.ParseInt(value, 10, 64)
		if err != nil || length < 0 {
			return ErrInvalidResponse
		}
		entry.ContentLength = &length
	}
	if value := strings.TrimSpace(property.LastModified); value != "" {
		modified, err := http.ParseTime(value)
		if err != nil {
			return ErrInvalidResponse
		}
		modified = modified.UTC()
		entry.ModifiedAt = &modified
	}
	var err error
	if entry.Permissions, err = boundedDAVText(property.Permissions, 256); err != nil {
		return err
	}
	if entry.OwnerID, err = boundedDAVText(property.OwnerID, 512); err != nil {
		return err
	}
	if entry.MountType, err = boundedDAVText(property.MountType, 128); err != nil {
		return err
	}
	if value := strings.ToLower(strings.TrimSpace(property.Encrypted)); value != "" {
		switch value {
		case "1", "true", "yes":
			truth := true
			entry.Encrypted = &truth
		case "0", "false", "no":
			falsity := false
			entry.Encrypted = &falsity
		default:
			return ErrInvalidResponse
		}
	}
	return nil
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
