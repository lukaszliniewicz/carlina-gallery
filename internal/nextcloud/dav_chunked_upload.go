package nextcloud

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

const (
	davChunkedUploadMinimumChunkBytes = 5 << 20
	davChunkedUploadMaximumChunkBytes = 64 << 20
	davChunkedUploadMaximumChunks     = 10000
	davChunkedUploadListingBytes      = 16 << 20
	davChunkedUploadIDMinimumBytes    = 32
	davChunkedUploadIDMaximumBytes    = 128
	davChunkedUploadVirtualFile       = ".file"
	davChunkedUploadVirtualTarget     = ".target"
)

// DAVChunkedUploadRequest is the closed Nextcloud chunked-upload v2 transport
// input. UploadID is a caller-persisted, high-entropy opaque identifier, not a
// user filename or URL. Content is a complete stream from offset zero on every
// attempt; the adapter consumes it sequentially while skipping verified remote
// chunks during a deterministic resume.
//
// FinalPath is a canonical path relative to the authenticated user's Files
// root. The client continues to own the base URL and credentials. ChunkSize is
// bounded and must meet Nextcloud's 5 MiB non-final-chunk minimum.
type DAVChunkedUploadRequest struct {
	UploadID      string
	FinalPath     string
	Content       io.Reader
	ContentLength int64
	MediaType     string
	SHA256        string
	ChunkSize     int64
	// Resume permits an exact final left by this persisted upload identity to
	// be accepted after process interruption. Fresh uploads keep it false.
	Resume bool
}

// DAVChunkedUploadResult is a verified final-object projection. It contains no
// credentials, source URL, staging collection path, or resumable upload ID.
type DAVChunkedUploadResult struct {
	Path          string
	ETag          string
	FileID        string
	ContentLength int64
}

type davChunkedUploadInput struct {
	uploadID  string
	finalPath string
	content   io.Reader
	length    int64
	mediaType string
	sha256    string
	chunkSize int64
	chunks    int
	resume    bool
}

type davChunkedUploadCollection struct {
	chunks map[int]int64
}

type davChunkedUploadMultistatus struct {
	Responses []davChunkedUploadResponse `xml:"response"`
}

type davChunkedUploadResponse struct {
	Href      string                       `xml:"href"`
	Propstats []davChunkedUploadPropstatus `xml:"propstat"`
}

type davChunkedUploadPropstatus struct {
	Status string                   `xml:"status"`
	Prop   davChunkedUploadProperty `xml:"prop"`
}

type davChunkedUploadProperty struct {
	ResourceType  davResourceType `xml:"resourcetype"`
	ContentLength string          `xml:"getcontentlength"`
}

const davChunkedUploadPropfindBody = `<?xml version="1.0" encoding="UTF-8"?>
<d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/><d:getcontentlength/></d:prop></d:propfind>`

// UploadDAVFileChunkedV2 publishes a large file via Nextcloud's v2 chunked
// WebDAV endpoint. It creates or inspects only the caller's exact opaque upload
// collection, uses ordered numeric chunks, and finalizes solely through the
// virtual .file MOVE with Overwrite:F. It never lists upload roots, redirects,
// creates user folders, overwrites the final path, or deletes a resumable
// collection after a remote ambiguity.
func (client *Client) UploadDAVFileChunkedV2(ctx context.Context, userID, loginName string, password []byte,
	request DAVChunkedUploadRequest) (DAVChunkedUploadResult, error) {
	input, err := validateDAVChunkedUploadInput(client, userID, loginName, password, request)
	if err != nil {
		return DAVChunkedUploadResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return DAVChunkedUploadResult{}, client.finishDAVChunkedUpload(ctx, userID, loginName, password, input, err)
	}

	if _, err := client.propfindDAVChunkedUploadFinal(ctx, userID, loginName, password, input); err == nil {
		if !input.resume {
			return DAVChunkedUploadResult{}, wrapDAVUploadError(DAVUploadStageFinalPreflight, ErrDAVConflict)
		}
		result, verifyErr := client.completeDAVChunkedUploadMove(ctx, userID, loginName, password, input)
		if verifyErr == nil {
			return result, nil
		}
		return DAVChunkedUploadResult{}, client.finishDAVChunkedUpload(ctx, userID, loginName, password, input,
			wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify, verifyErr))
	} else if !errors.Is(err, ErrDAVNotFound) {
		return DAVChunkedUploadResult{}, client.finishDAVChunkedUpload(ctx, userID, loginName, password, input,
			wrapDAVUploadError(DAVUploadStageFinalPreflight, err))
	}

	collection, err := client.ensureDAVChunkedUploadCollection(ctx, userID, loginName, password, input)
	if err != nil {
		return DAVChunkedUploadResult{}, client.finishDAVChunkedUpload(ctx, userID, loginName, password, input,
			wrapDAVUploadError(DAVUploadStageStagingPreflight, err))
	}

	source := newDAVChunkedUploadSource(input.content, input.length, input.sha256)
	for index := 1; index <= input.chunks; index++ {
		chunkLength := input.chunkLength(index)
		chunk, readErr := source.read(chunkLength)
		if readErr != nil {
			return DAVChunkedUploadResult{}, client.finishDAVChunkedUpload(ctx, userID, loginName, password, input,
				wrapDAVUploadError(DAVUploadStageStagingPut, readErr))
		}
		remoteLength, exists := collection.chunks[index]
		if exists && remoteLength == chunkLength {
			continue
		}
		if err := client.putDAVChunkedUploadChunk(ctx, userID, loginName, password, input, index, chunk, exists); err != nil {
			err = wrapDAVUploadError(DAVUploadStageStagingPut, err)
			return DAVChunkedUploadResult{}, client.finishDAVChunkedUpload(ctx, userID, loginName, password, input, err)
		}
	}
	if err := source.verify(); err != nil {
		err = wrapDAVUploadError(DAVUploadStageFinalHashVerify, err)
		return DAVChunkedUploadResult{}, client.finishDAVChunkedUpload(ctx, userID, loginName, password, input, err)
	}

	// A known cancellation before this point has not invoked MOVE, so the
	// caller's owned resumable collection may be aborted. Once MOVE is invoked,
	// however, every timeout or cancellation is an ambiguous publication and
	// reconciliation must preserve the collection as evidence.
	if err := ctx.Err(); err != nil {
		return DAVChunkedUploadResult{}, client.finishDAVChunkedUpload(ctx, userID, loginName, password, input, err)
	}
	if err := client.moveDAVChunkedUploadFile(ctx, userID, loginName, password, input); err != nil {
		err = wrapDAVUploadError(DAVUploadStagePublishMove, err)
		return client.resolveDAVChunkedUploadMove(userID, loginName, password, input, err)
	}
	result, err := client.completeDAVChunkedUploadMove(ctx, userID, loginName, password, input)
	if err == nil {
		return result, nil
	}
	return client.resolveDAVChunkedUploadMove(userID, loginName, password, input, err)
}

func validateDAVChunkedUploadInput(client *Client, userID, loginName string, password []byte,
	request DAVChunkedUploadRequest) (davChunkedUploadInput, error) {
	if client == nil || client.baseURL == nil || client.httpClient == nil ||
		validateIdentifier(userID, 512) != nil || validateIdentifier(loginName, 512) != nil ||
		len(password) < 16 || len(password) > 4096 || request.Content == nil || request.ContentLength < 1 {
		return davChunkedUploadInput{}, ErrInvalidResponse
	}
	if !validDAVChunkedUploadID(request.UploadID) {
		return davChunkedUploadInput{}, ErrInvalidResponse
	}
	finalPath, err := canonicalDAVUploadPath(request.FinalPath)
	if err != nil || finalPath == "/" || isDAVUploadReservedPath(path.Dir(finalPath)) ||
		strings.HasPrefix(path.Base(finalPath), davUploadStagingPrefix) {
		return davChunkedUploadInput{}, ErrInvalidResponse
	}
	mediaType, err := normalizeDAVUploadMediaType(request.MediaType)
	if err != nil {
		return davChunkedUploadInput{}, ErrInvalidResponse
	}
	digest, err := normalizeDAVUploadSHA256(request.SHA256)
	if err != nil {
		return davChunkedUploadInput{}, ErrInvalidResponse
	}
	if request.ChunkSize < davChunkedUploadMinimumChunkBytes || request.ChunkSize > davChunkedUploadMaximumChunkBytes {
		return davChunkedUploadInput{}, ErrInvalidResponse
	}
	chunkCount := (request.ContentLength-1)/request.ChunkSize + 1
	if chunkCount < 1 || chunkCount > davChunkedUploadMaximumChunks {
		return davChunkedUploadInput{}, ErrInvalidResponse
	}
	return davChunkedUploadInput{
		uploadID: request.UploadID, finalPath: finalPath, content: request.Content,
		length: request.ContentLength, mediaType: mediaType, sha256: digest,
		chunkSize: request.ChunkSize, chunks: int(chunkCount), resume: request.Resume,
	}, nil
}

func validDAVChunkedUploadID(value string) bool {
	if len(value) < davChunkedUploadIDMinimumBytes || len(value) > davChunkedUploadIDMaximumBytes {
		return false
	}
	for _, character := range value {
		if (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') &&
			(character < '0' || character > '9') && character != '-' && character != '_' {
			return false
		}
	}
	return true
}

func (input davChunkedUploadInput) chunkLength(index int) int64 {
	if index < input.chunks {
		return input.chunkSize
	}
	return input.length - int64(index-1)*input.chunkSize
}

func davChunkedUploadChunkName(index int) string {
	return fmt.Sprintf("%08d", index)
}

func (client *Client) ensureDAVChunkedUploadCollection(ctx context.Context, userID, loginName string, password []byte,
	input davChunkedUploadInput) (davChunkedUploadCollection, error) {
	created, createErr := client.mkcolDAVChunkedUpload(ctx, userID, loginName, password, input)
	if createErr != nil && !errors.Is(createErr, ErrDAVConflict) && !errors.Is(createErr, ErrDAVUnavailable) &&
		!errors.Is(createErr, context.Canceled) && !errors.Is(createErr, context.DeadlineExceeded) {
		return davChunkedUploadCollection{}, createErr
	}
	collection, inspectErr := client.propfindDAVChunkedUploadCollection(ctx, userID, loginName, password, input)
	if inspectErr == nil {
		return collection, nil
	}
	if created && errors.Is(inspectErr, ErrDAVNotFound) {
		return davChunkedUploadCollection{}, ErrDAVUnavailable
	}
	if errors.Is(createErr, context.Canceled) || errors.Is(createErr, context.DeadlineExceeded) || errors.Is(createErr, ErrDAVUnavailable) {
		return davChunkedUploadCollection{}, ErrDAVUploadPending
	}
	return davChunkedUploadCollection{}, inspectErr
}

func (client *Client) mkcolDAVChunkedUpload(ctx context.Context, userID, loginName string, password []byte,
	input davChunkedUploadInput) (bool, error) {
	target := client.davChunkedUploadCollectionURL(userID, input.uploadID)
	request, err := http.NewRequestWithContext(ctx, "MKCOL", target.String(), http.NoBody)
	if err != nil {
		return false, ErrDAVUnavailable
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	client.setDAVChunkedUploadHeaders(request, userID, input)
	response, err := client.davUploadHTTPClient().Do(request)
	if err != nil {
		return false, davUploadTransportError(ctx, err)
	}
	defer response.Body.Close()
	client.discardDAVUploadBody(response.Body)
	switch response.StatusCode {
	case http.StatusCreated:
		return true, nil
	case http.StatusMethodNotAllowed, http.StatusConflict, http.StatusPreconditionFailed:
		// The next exact Depth:1 PROPFIND distinguishes a resumable collection
		// from an unrelated or malformed object without listing an upload root.
		return false, ErrDAVConflict
	case http.StatusUnauthorized:
		return false, ErrUnauthorized
	case http.StatusForbidden:
		return false, ErrDAVForbidden
	case http.StatusNotFound:
		return false, ErrDAVNotFound
	default:
		return false, davUnavailable(response.StatusCode)
	}
}

func (client *Client) propfindDAVChunkedUploadCollection(ctx context.Context, userID, loginName string, password []byte,
	input davChunkedUploadInput) (davChunkedUploadCollection, error) {
	target := client.davChunkedUploadCollectionURL(userID, input.uploadID)
	request, err := http.NewRequestWithContext(ctx, "PROPFIND", target.String(), strings.NewReader(davChunkedUploadPropfindBody))
	if err != nil {
		return davChunkedUploadCollection{}, ErrDAVUnavailable
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	client.setDAVChunkedUploadHeaders(request, userID, input)
	request.Header.Set("Content-Type", "application/xml; charset=utf-8")
	request.Header.Set("Depth", "1")
	response, err := client.davUploadHTTPClient().Do(request)
	if err != nil {
		return davChunkedUploadCollection{}, davUploadTransportError(ctx, err)
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusUnauthorized:
		client.discardDAVUploadBody(response.Body)
		return davChunkedUploadCollection{}, ErrUnauthorized
	case http.StatusForbidden:
		client.discardDAVUploadBody(response.Body)
		return davChunkedUploadCollection{}, ErrDAVForbidden
	case http.StatusNotFound:
		client.discardDAVUploadBody(response.Body)
		return davChunkedUploadCollection{}, ErrDAVNotFound
	case http.StatusMultiStatus:
	default:
		client.discardDAVUploadBody(response.Body)
		return davChunkedUploadCollection{}, davUnavailable(response.StatusCode)
	}
	document, err := io.ReadAll(io.LimitReader(response.Body, davChunkedUploadListingBytes+1))
	if err != nil || len(document) > davChunkedUploadListingBytes {
		return davChunkedUploadCollection{}, ErrInvalidResponse
	}
	return client.parseDAVChunkedUploadCollection(document, userID, input)
}

func (client *Client) parseDAVChunkedUploadCollection(document []byte, userID string,
	input davChunkedUploadInput) (davChunkedUploadCollection, error) {
	var multistatus davChunkedUploadMultistatus
	decoder := xml.NewDecoder(bytes.NewReader(document))
	decoder.Strict = true
	if err := decoder.Decode(&multistatus); err != nil || len(multistatus.Responses) == 0 ||
		len(multistatus.Responses) > davChunkedUploadMaximumChunks+3 {
		return davChunkedUploadCollection{}, ErrInvalidResponse
	}
	root := client.davChunkedUploadCollectionURL(userID, input.uploadID)
	rootPath := strings.TrimSuffix(root.Path, "/")
	seen := make(map[string]struct{}, len(multistatus.Responses))
	collection := davChunkedUploadCollection{chunks: make(map[int]int64)}
	hasRoot := false
	for _, response := range multistatus.Responses {
		responsePath, err := client.resolveDAVChunkedUploadHref(response.Href, rootPath)
		if err != nil {
			return davChunkedUploadCollection{}, err
		}
		if _, exists := seen[responsePath]; exists {
			return davChunkedUploadCollection{}, ErrInvalidResponse
		}
		seen[responsePath] = struct{}{}
		property, ok, err := parseDAVChunkedUploadProperty(response.Propstats)
		if err != nil {
			return davChunkedUploadCollection{}, err
		}
		if !ok {
			return davChunkedUploadCollection{}, ErrInvalidResponse
		}
		if responsePath == rootPath {
			if hasRoot || !property.ResourceType.IsCollection {
				return davChunkedUploadCollection{}, ErrDAVConflict
			}
			hasRoot = true
			continue
		}
		name := strings.TrimPrefix(responsePath, rootPath+"/")
		if name == davChunkedUploadVirtualFile || name == davChunkedUploadVirtualTarget {
			if property.ResourceType.IsCollection || property.ContentLength == nil {
				return davChunkedUploadCollection{}, ErrDAVConflict
			}
			continue
		}
		index, err := parseDAVChunkedUploadChunkName(name, input.chunks)
		if err != nil || property.ResourceType.IsCollection || property.ContentLength == nil {
			return davChunkedUploadCollection{}, ErrDAVConflict
		}
		collection.chunks[index] = *property.ContentLength
	}
	if !hasRoot {
		return davChunkedUploadCollection{}, ErrInvalidResponse
	}
	return collection, nil
}

type davChunkedUploadParsedProperty struct {
	ResourceType  struct{ IsCollection bool }
	ContentLength *int64
}

func parseDAVChunkedUploadProperty(propstats []davChunkedUploadPropstatus) (davChunkedUploadParsedProperty, bool, error) {
	var result davChunkedUploadParsedProperty
	sawSuccess := false
	for _, propstat := range propstats {
		if !strings.Contains(propstat.Status, " 200 ") {
			continue
		}
		if sawSuccess {
			return davChunkedUploadParsedProperty{}, false, ErrInvalidResponse
		}
		sawSuccess = true
		result.ResourceType.IsCollection = propstat.Prop.ResourceType.Collection != nil
		if value := strings.TrimSpace(propstat.Prop.ContentLength); value != "" {
			length, err := strconv.ParseInt(value, 10, 64)
			if err != nil || length < 0 {
				return davChunkedUploadParsedProperty{}, false, ErrInvalidResponse
			}
			result.ContentLength = &length
		}
	}
	return result, sawSuccess, nil
}

func (client *Client) resolveDAVChunkedUploadHref(rawHref, rootPath string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawHref))
	if err != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
		(parsed.IsAbs() && (!client.sameServerURL(parsed) || !client.withinBasePath(parsed))) {
		return "", ErrInvalidResponse
	}
	escaped := strings.ToLower(parsed.EscapedPath())
	if strings.Contains(escaped, "%2f") || strings.Contains(escaped, "%5c") {
		return "", ErrInvalidResponse
	}
	responsePath := strings.TrimSuffix(parsed.Path, "/")
	if responsePath != rootPath && !strings.HasPrefix(responsePath, rootPath+"/") {
		return "", ErrInvalidResponse
	}
	child := strings.TrimPrefix(responsePath, rootPath+"/")
	if responsePath != rootPath && (child == "" || strings.Contains(child, "/")) {
		return "", ErrInvalidResponse
	}
	return responsePath, nil
}

func parseDAVChunkedUploadChunkName(name string, maximum int) (int, error) {
	if len(name) != 8 {
		return 0, ErrInvalidResponse
	}
	parsed, err := strconv.Atoi(name)
	if err != nil || parsed < 1 || parsed > maximum || davChunkedUploadChunkName(parsed) != name {
		return 0, ErrInvalidResponse
	}
	return parsed, nil
}

func (client *Client) putDAVChunkedUploadChunk(ctx context.Context, userID, loginName string, password []byte,
	input davChunkedUploadInput, index int, chunk []byte, mayReplace bool) error {
	target := client.davChunkedUploadChunkURL(userID, input.uploadID, index)
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, target.String(), bytes.NewReader(chunk))
	if err != nil {
		return ErrDAVUnavailable
	}
	request.ContentLength = int64(len(chunk))
	client.setAuthenticatedHeaders(request, loginName, password)
	client.setDAVChunkedUploadHeaders(request, userID, input)
	request.Header.Set("Content-Type", "application/octet-stream")
	response, err := client.davUploadHTTPClient().Do(request)
	if err != nil {
		return davUploadTransportError(ctx, err)
	}
	defer response.Body.Close()
	client.discardDAVUploadBody(response.Body)
	switch response.StatusCode {
	case http.StatusCreated:
		return nil
	case http.StatusNoContent:
		if mayReplace {
			return nil
		}
		return ErrDAVConflict
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusForbidden:
		return ErrDAVForbidden
	case http.StatusNotFound:
		return ErrDAVNotFound
	case http.StatusConflict, http.StatusPreconditionFailed:
		return ErrDAVConflict
	default:
		return davUnavailable(response.StatusCode)
	}
}

func (client *Client) moveDAVChunkedUploadFile(ctx context.Context, userID, loginName string, password []byte,
	input davChunkedUploadInput) error {
	source := client.davChunkedUploadFileURL(userID, input.uploadID)
	request, err := http.NewRequestWithContext(ctx, "MOVE", source.String(), http.NoBody)
	if err != nil {
		return ErrDAVUnavailable
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	client.setDAVChunkedUploadHeaders(request, userID, input)
	request.Header.Set("Overwrite", "F")
	response, err := client.davUploadHTTPClient().Do(request)
	if err != nil {
		return davUploadTransportError(ctx, err)
	}
	defer response.Body.Close()
	client.discardDAVUploadBody(response.Body)
	switch response.StatusCode {
	case http.StatusCreated:
		return nil
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusForbidden:
		return ErrDAVForbidden
	case http.StatusNotFound:
		return ErrDAVNotFound
	case http.StatusConflict, http.StatusPreconditionFailed, http.StatusNoContent:
		return ErrDAVConflict
	default:
		return davUnavailable(response.StatusCode)
	}
}

func (client *Client) verifyDAVChunkedUploadFinal(ctx context.Context, userID, loginName string, password []byte,
	input davChunkedUploadInput) (DAVChunkedUploadResult, error) {
	object, err := client.propfindDAVChunkedUploadFinal(ctx, userID, loginName, password, input)
	if err != nil {
		return DAVChunkedUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify, err)
	}
	if err := verifyDAVUploadObject(object, davUploadInput{length: input.length, sha256: input.sha256}); err != nil {
		return DAVChunkedUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify, err)
	}
	result := davUploadResult(object.entry)
	return DAVChunkedUploadResult(result), nil
}

// completeDAVChunkedUploadMove proves that the final object is exact and that
// the exact owned upload collection has disappeared. A successful MOVE response
// alone cannot establish either condition under cancellation or a proxy fault.
func (client *Client) completeDAVChunkedUploadMove(ctx context.Context, userID, loginName string, password []byte,
	input davChunkedUploadInput) (DAVChunkedUploadResult, error) {
	result, err := client.verifyDAVChunkedUploadFinal(ctx, userID, loginName, password, input)
	if err != nil {
		return DAVChunkedUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify, err)
	}
	if _, err := client.propfindDAVChunkedUploadCollection(ctx, userID, loginName, password, input); errors.Is(err, ErrDAVNotFound) {
		return result, nil
	} else if err == nil {
		return DAVChunkedUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveStagingVerify, ErrDAVUploadPending)
	} else {
		return DAVChunkedUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveStagingVerify, err)
	}
}

func (client *Client) propfindDAVChunkedUploadFinal(ctx context.Context, userID, loginName string, password []byte,
	input davChunkedUploadInput) (davUploadObject, error) {
	target := client.davUploadURL(userID, input.finalPath)
	request, err := http.NewRequestWithContext(ctx, "PROPFIND", target.String(), strings.NewReader(davUploadPropfindBody))
	if err != nil {
		return davUploadObject{}, ErrDAVUnavailable
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	client.setDAVChunkedUploadHeaders(request, userID, input)
	request.Header.Set("Content-Type", "application/xml; charset=utf-8")
	request.Header.Set("Depth", "0")
	response, err := client.davUploadHTTPClient().Do(request)
	if err != nil {
		return davUploadObject{}, davUploadTransportError(ctx, err)
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusUnauthorized:
		client.discardDAVUploadBody(response.Body)
		return davUploadObject{}, ErrUnauthorized
	case http.StatusForbidden:
		client.discardDAVUploadBody(response.Body)
		return davUploadObject{}, ErrDAVForbidden
	case http.StatusNotFound:
		client.discardDAVUploadBody(response.Body)
		return davUploadObject{}, ErrDAVNotFound
	case http.StatusConflict:
		client.discardDAVUploadBody(response.Body)
		return davUploadObject{}, ErrDAVConflict
	case http.StatusPreconditionFailed:
		client.discardDAVUploadBody(response.Body)
		return davUploadObject{}, ErrDAVPrecondition
	case http.StatusMultiStatus:
	default:
		client.discardDAVUploadBody(response.Body)
		return davUploadObject{}, davUnavailable(response.StatusCode)
	}
	document, err := io.ReadAll(io.LimitReader(response.Body, maxDAVResponseBytes+1))
	if err != nil || len(document) > maxDAVResponseBytes {
		return davUploadObject{}, ErrInvalidResponse
	}
	return client.parseDAVUploadObject(document, response.Header.Get("X-Hash"), userID, input.finalPath)
}

// resolveDAVChunkedUploadMove uses a fresh, bounded context because the caller
// context may be cancelled precisely when the server applies MOVE. It never
// retries MOVE or deletes the upload collection: only an exact final object and
// a definitely absent exact collection establish success.
func (client *Client) resolveDAVChunkedUploadMove(userID, loginName string, password []byte,
	input davChunkedUploadInput, original error) (DAVChunkedUploadResult, error) {
	if !davUploadMoveOutcomeAmbiguous(original) && !errors.Is(original, ErrDAVUploadPending) &&
		!errors.Is(original, ErrDAVPrecondition) && !errors.Is(original, ErrDAVNotFound) {
		return DAVChunkedUploadResult{}, original
	}
	reconcileContext, cancel := context.WithTimeout(context.Background(), davUploadCleanupTimeout)
	defer cancel()

	result, finalErr := client.verifyDAVChunkedUploadFinal(reconcileContext, userID, loginName, password, input)
	if finalErr == nil {
		if _, collectionErr := client.propfindDAVChunkedUploadCollection(reconcileContext, userID, loginName, password, input); errors.Is(collectionErr, ErrDAVNotFound) {
			return result, nil
		}
		// A present collection, an auth failure, or a transient collection probe
		// cannot prove publication completed. Preserve it for durable recovery.
		return DAVChunkedUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveStagingVerify, ErrDAVUploadPending)
	}
	if errors.Is(finalErr, ErrDAVPrecondition) {
		return DAVChunkedUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify, ErrDAVConflict)
	}
	if errors.Is(finalErr, ErrUnauthorized) || errors.Is(finalErr, ErrDAVForbidden) {
		return DAVChunkedUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify, finalErr)
	}
	// Both a definitely absent final and every unavailable/invalid response are
	// pending after MOVE. Retrying MOVE or deleting evidence could lose data.
	return DAVChunkedUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify, ErrDAVUploadPending)
}

func (client *Client) finishDAVChunkedUpload(ctx context.Context, userID, loginName string, password []byte,
	input davChunkedUploadInput, original error) error {
	if !errors.Is(ctx.Err(), context.Canceled) {
		return original
	}
	original = ctx.Err()
	if err := client.abortDAVChunkedUpload(userID, loginName, password, input); err != nil {
		return errors.Join(original, err)
	}
	return original
}

func (client *Client) abortDAVChunkedUpload(userID, loginName string, password []byte, input davChunkedUploadInput) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), davUploadCleanupTimeout)
	defer cancel()
	target := client.davChunkedUploadCollectionURL(userID, input.uploadID)
	request, err := http.NewRequestWithContext(cleanupContext, http.MethodDelete, target.String(), http.NoBody)
	if err != nil {
		return ErrDAVCleanupAmbiguous
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	client.setDAVChunkedUploadHeaders(request, userID, input)
	response, err := client.davUploadHTTPClient().Do(request)
	if err != nil {
		return ErrDAVCleanupAmbiguous
	}
	defer response.Body.Close()
	client.discardDAVUploadBody(response.Body)
	if response.StatusCode == http.StatusNoContent || response.StatusCode == http.StatusNotFound {
		return nil
	}
	return ErrDAVCleanupAmbiguous
}

func (client *Client) setDAVChunkedUploadHeaders(request *http.Request, userID string, input davChunkedUploadInput) {
	request.Header.Set("Destination", client.davUploadURL(userID, input.finalPath).String())
	request.Header.Set("OC-Total-Length", strconv.FormatInt(input.length, 10))
}

func (client *Client) davChunkedUploadCollectionURL(userID, uploadID string) *url.URL {
	return client.endpoint("remote.php", "dav", "uploads", userID, uploadID)
}

func (client *Client) davChunkedUploadChunkURL(userID, uploadID string, index int) *url.URL {
	return client.endpoint("remote.php", "dav", "uploads", userID, uploadID, davChunkedUploadChunkName(index))
}

func (client *Client) davChunkedUploadFileURL(userID, uploadID string) *url.URL {
	return client.endpoint("remote.php", "dav", "uploads", userID, uploadID, ".file")
}

type davChunkedUploadSource struct {
	reader    io.Reader
	remaining int64
	hash      hash.Hash
	expected  string
}

func newDAVChunkedUploadSource(reader io.Reader, length int64, expectedSHA256 string) *davChunkedUploadSource {
	result := &davChunkedUploadSource{reader: reader, remaining: length, expected: expectedSHA256}
	if expectedSHA256 != "" {
		result.hash = sha256.New()
	}
	return result
}

func (source *davChunkedUploadSource) read(length int64) ([]byte, error) {
	if length < 1 || length > source.remaining || length > davChunkedUploadMaximumChunkBytes {
		return nil, ErrInvalidResponse
	}
	chunk := make([]byte, int(length))
	if _, err := io.ReadFull(source.reader, chunk); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, ErrDAVPrecondition
		}
		return nil, fmt.Errorf("%w: %s", ErrDAVUnavailable, observability.Cause(err))
	}
	source.remaining -= length
	if source.hash != nil {
		_, _ = source.hash.Write(chunk)
	}
	return chunk, nil
}

func (source *davChunkedUploadSource) verify() error {
	if source.remaining != 0 {
		return ErrDAVPrecondition
	}
	var extra [1]byte
	count, err := source.reader.Read(extra[:])
	if count != 0 {
		return ErrDAVPrecondition
	}
	if err != nil && !errors.Is(err, io.EOF) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return ErrDAVUnavailable
	}
	if source.expected != "" && fmt.Sprintf("%x", source.hash.Sum(nil)) != source.expected {
		return ErrDAVPrecondition
	}
	return nil
}
