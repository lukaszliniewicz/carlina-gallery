package nextcloud

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode"
)

const (
	davUploadStagingPrefix                 = ".carlina-upload-"
	davUploadStagingTokenMinimumCharacters = 16
	davUploadStagingTokenMaximumCharacters = 128
	davUploadStagingExtensionMaximumBytes  = 32
	davUploadCleanupTimeout                = 10 * time.Second
)

var (
	// ErrDAVConflict means a remote object prevents the requested no-overwrite
	// publication. It never implies that the existing final object was changed.
	ErrDAVConflict = errors.New("nextcloud DAV destination conflicts with an existing object")
	// ErrDAVUnavailable means the server did not provide a trustworthy outcome.
	ErrDAVUnavailable = errors.New("nextcloud DAV service is unavailable")
	// ErrDAVUploadPending means a MOVE may have been accepted but its result
	// could not be classified. Callers must reconcile, not retry the MOVE.
	ErrDAVUploadPending = errors.New("nextcloud DAV upload outcome is pending")
	// ErrDAVCleanupAmbiguous means the exact temporary staging object could not
	// be conclusively removed. It is always joined with the triggering error.
	ErrDAVCleanupAmbiguous = errors.New("nextcloud DAV upload staging cleanup is ambiguous")
)

// DAVUploadRequest describes one caller-owned, bounded DAV publication. All
// paths are canonical, absolute paths relative to the authenticated user's
// DAV Files root; callers cannot supply an origin, full URL, or credentials.
//
// ParentPath is an existing writable collection. FinalPath and StagingPath
// must be direct children of it. StagingPath must have the reserved hidden
// Carlina filename prefix, an opaque unique token, and the caller's canonical
// safe staging suffix. The adapter never creates a collection and never PUTs
// FinalPath directly.
type DAVUploadRequest struct {
	ParentPath    string
	FinalPath     string
	StagingPath   string
	StagingSuffix string
	Content       io.Reader
	ContentLength int64
	MediaType     string
	SHA256        string
}

// DAVUploadRecoveryRequest identifies one previously started ordinary DAV
// publication. It intentionally has no Content: recovery only proves and
// finalizes an exact existing staging object; callers use UploadDAVFile for a
// fresh PUT when both known objects are absent.
type DAVUploadRecoveryRequest struct {
	ParentPath    string
	FinalPath     string
	StagingPath   string
	StagingSuffix string
	ContentLength int64
	MediaType     string
	SHA256        string
}

// DAVLegacyUploadRecoveryRequest identifies the unsuffixed staging name used
// by pre-extension ordinary uploads. It exists only to fence resumed durable
// intents before they can switch to the current suffixed staging identity.
type DAVLegacyUploadRecoveryRequest struct {
	ParentPath    string
	FinalPath     string
	StagingPath   string
	ContentLength int64
	MediaType     string
	SHA256        string
}

// DAVUploadResult is a safe internal projection of a verified final object.
// It is intentionally not an API response type. A weak or missing ETag is
// represented by the empty string because it is not a safe concurrency fact.
type DAVUploadResult struct {
	Path          string
	ETag          string
	FileID        string
	ContentLength int64
	MediaType     string
}

type davUploadInput struct {
	parentPath  string
	finalPath   string
	stagingPath string
	content     io.Reader
	length      int64
	mediaType   string
	sha256      string
}

type davUploadObject struct {
	entry     DAVEntry
	checksums string
	xHash     string
}

type davUploadMultistatus struct {
	Responses []davUploadResponse `xml:"response"`
}

type davUploadResponse struct {
	Href      string                 `xml:"href"`
	Propstats []davUploadPropstatXML `xml:"propstat"`
}

type davUploadPropstatXML struct {
	Status string               `xml:"status"`
	Prop   davUploadPropertyXML `xml:"prop"`
}

type davUploadPropertyXML struct {
	ResourceType  davResourceType `xml:"resourcetype"`
	ETag          string          `xml:"getetag"`
	ContentLength string          `xml:"getcontentlength"`
	ContentType   string          `xml:"getcontenttype"`
	FileID        string          `xml:"fileid"`
	Permissions   string          `xml:"permissions"`
	Checksums     string          `xml:"checksums"`
}

const davUploadPropfindBody = `<?xml version="1.0" encoding="UTF-8"?>
<d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">
  <d:prop>
    <d:resourcetype/><d:getetag/><d:getcontentlength/><d:getcontenttype/>
    <oc:fileid/><oc:permissions/><oc:checksums/>
  </d:prop>
</d:propfind>`

// UploadDAVFile publishes one immutable upload through a private, caller-unique
// staging object. It proves a writable parent, refuses an existing final or
// staging object, streams the exact declared byte length to staging, validates
// both remote objects, and uses MOVE with Overwrite:F for no-overwrite publish.
// It deliberately does not create directories, crawl, chunk, or retry a MOVE.
func (client *Client) UploadDAVFile(ctx context.Context, userID, loginName string, password []byte,
	request DAVUploadRequest) (DAVUploadResult, error) {
	input, err := validateDAVUploadInput(client, userID, loginName, password, request)
	if err != nil {
		return DAVUploadResult{}, err
	}

	parent, err := client.propfindDAVUploadObject(ctx, userID, loginName, password, input.parentPath)
	if err != nil {
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStageParentProbe, err)
	}
	if !parent.entry.IsCollection || !davUploadMayCreateChild(parent.entry.Permissions) {
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStageParentProbe, ErrDAVForbidden)
	}

	// A preflight avoids creating a temporary object for a known conflict. MOVE
	// with Overwrite:F remains the authoritative race-safe final guard.
	if _, err := client.propfindDAVUploadObject(ctx, userID, loginName, password, input.finalPath); err == nil {
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStageFinalPreflight, ErrDAVConflict)
	} else if !errors.Is(err, ErrDAVNotFound) {
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStageFinalPreflight, err)
	}
	if _, err := client.propfindDAVUploadObject(ctx, userID, loginName, password, input.stagingPath); err == nil {
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStageStagingPreflight, ErrDAVConflict)
	} else if !errors.Is(err, ErrDAVNotFound) {
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStageStagingPreflight, err)
	}

	stagingMayExist := true
	reader := &davUploadReader{reader: input.content, remaining: input.length}
	if input.sha256 != "" {
		reader.hash = sha256.New()
	}
	if err := client.putDAVUploadObject(ctx, userID, loginName, password, input, reader); err != nil {
		err = wrapDAVUploadError(DAVUploadStageStagingPut, err)
		return DAVUploadResult{}, client.finishDAVUploadFailure(userID, loginName, password, input.stagingPath, stagingMayExist, err)
	}
	if err := reader.verify(input.sha256); err != nil {
		err = wrapDAVUploadError(DAVUploadStageStagingPut, err)
		return DAVUploadResult{}, client.finishDAVUploadFailure(userID, loginName, password, input.stagingPath, stagingMayExist, err)
	}

	staging, err := client.propfindDAVUploadObject(ctx, userID, loginName, password, input.stagingPath)
	if err != nil {
		err = wrapDAVUploadError(DAVUploadStageStagingVerify, err)
		return DAVUploadResult{}, client.finishDAVUploadFailure(userID, loginName, password, input.stagingPath, stagingMayExist, err)
	}
	if err := verifyDAVUploadObject(staging, input); err != nil {
		err = wrapDAVUploadError(DAVUploadStageStagingVerify, err)
		return DAVUploadResult{}, client.finishDAVUploadFailure(userID, loginName, password, input.stagingPath, stagingMayExist, err)
	}

	if err := client.moveDAVUploadObject(ctx, userID, loginName, password, input.stagingPath, input.finalPath); err != nil {
		err = wrapDAVUploadError(DAVUploadStagePublishMove, err)
		if davUploadMoveOutcomeAmbiguous(err) {
			result, classified, resolved := client.resolveDAVUploadMove(userID, loginName, password, input)
			if resolved {
				return result, nil
			}
			if classified != nil {
				err = classified
			}
		}
		if errors.Is(err, ErrDAVUploadPending) {
			return DAVUploadResult{}, err
		}
		return DAVUploadResult{}, client.finishDAVUploadFailure(userID, loginName, password, input.stagingPath, stagingMayExist, err)
	}

	result, err := client.completeDAVUploadMove(ctx, userID, loginName, password, input)
	if err == nil {
		return result, nil
	}
	if davUploadMoveOutcomeAmbiguous(err) {
		resolvedResult, classified, resolved := client.resolveDAVUploadMove(userID, loginName, password, input)
		if resolved {
			return resolvedResult, nil
		}
		if classified != nil {
			err = classified
		}
	}
	if errors.Is(err, ErrDAVUploadPending) {
		return DAVUploadResult{}, err
	}
	return DAVUploadResult{}, client.finishDAVUploadFailure(userID, loginName, password, input.stagingPath, stagingMayExist, err)
}

// RecoverDAVUpload reconciles one caller-owned ordinary DAV staging path after
// a process interruption. It inspects only the canonical final and staging
// paths. An exact staging object with no final is finalized by the same
// Overwrite:F MOVE used by UploadDAVFile; it never re-PUTs, deletes, lists, or
// alters the final object. Remote uncertainty after a MOVE attempt is resolved
// through exact probes and otherwise remains pending for durable recovery.
func (client *Client) RecoverDAVUpload(ctx context.Context, userID, loginName string, password []byte,
	request DAVUploadRecoveryRequest) (DAVUploadResult, error) {
	input, err := validateDAVUploadRecoveryInput(client, userID, loginName, password, request)
	if err != nil {
		return DAVUploadResult{}, err
	}
	return client.recoverDAVUpload(ctx, userID, loginName, password, input, false)
}

// RecoverLegacyDAVUpload fences a resumed ordinary intent against its exact
// pre-extension staging identity. It probes only the known final and legacy
// staging paths: both absent permits the caller to use the current suffixed
// identity; any other state is reconciled or remains pending without creating
// a second staging object.
func (client *Client) RecoverLegacyDAVUpload(ctx context.Context, userID, loginName string, password []byte,
	request DAVLegacyUploadRecoveryRequest) (DAVUploadResult, error) {
	input, err := validateDAVLegacyUploadRecoveryInput(client, userID, loginName, password, request)
	if err != nil {
		return DAVUploadResult{}, err
	}
	return client.recoverDAVUpload(ctx, userID, loginName, password, input, true)
}

func (client *Client) recoverDAVUpload(ctx context.Context, userID, loginName string, password []byte,
	input davUploadInput, legacyStaging bool,
) (DAVUploadResult, error) {

	final, finalErr := client.propfindDAVUploadObject(ctx, userID, loginName, password, input.finalPath)
	staging, stagingErr := client.propfindDAVUploadObject(ctx, userID, loginName, password, input.stagingPath)

	// Verify each existing object before interpreting the pair. A mismatch is
	// never ours to publish or remove, even if the other object is absent.
	if finalErr == nil {
		if err := verifyDAVUploadObject(final, input); err != nil {
			return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify, ErrDAVConflict)
		}
	}
	if stagingErr == nil {
		if err := verifyDAVUploadStagingObject(staging, input, legacyStaging); err != nil {
			return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveStagingVerify, ErrDAVConflict)
		}
	}
	if errors.Is(finalErr, ErrDAVConflict) || errors.Is(finalErr, ErrDAVPrecondition) ||
		errors.Is(stagingErr, ErrDAVConflict) || errors.Is(stagingErr, ErrDAVPrecondition) {
		if errors.Is(finalErr, ErrDAVConflict) || errors.Is(finalErr, ErrDAVPrecondition) {
			return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify, ErrDAVConflict)
		}
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveStagingVerify, ErrDAVConflict)
	}

	if finalErr == nil {
		if errors.Is(stagingErr, ErrDAVNotFound) {
			return davUploadResult(final.entry), nil
		}
		// An exact final with a remaining exact staging object is not proof that
		// a prior MOVE finished. Preserve that evidence for a later reconciler.
		return DAVUploadResult{}, ErrDAVUploadPending
	}
	if !errors.Is(finalErr, ErrDAVNotFound) {
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify,
			classifyDAVUploadRecoveryProbeError(finalErr))
	}
	if errors.Is(stagingErr, ErrDAVNotFound) {
		return DAVUploadResult{}, ErrDAVNotFound
	}
	if stagingErr != nil {
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveStagingVerify,
			classifyDAVUploadRecoveryProbeError(stagingErr))
	}

	if err := client.moveDAVUploadObject(ctx, userID, loginName, password, input.stagingPath, input.finalPath); err != nil {
		err = wrapDAVUploadError(DAVUploadStagePublishMove, err)
		if !davUploadMoveOutcomeAmbiguous(err) {
			return DAVUploadResult{}, err
		}
		return client.reconcileDAVUploadRecoveryMove(userID, loginName, password, input)
	}
	if result, err := client.completeDAVUploadMove(ctx, userID, loginName, password, input); err == nil {
		return result, nil
	}
	return client.reconcileDAVUploadRecoveryMove(userID, loginName, password, input)
}

// classifyDAVUploadRecoveryProbeError keeps transport and parsing failures
// pending rather than treating them as absence. Authentication and an explicit
// DAV conflict are actionable facts and retain their existing typed errors.
func classifyDAVUploadRecoveryProbeError(err error) error {
	if errors.Is(err, ErrDAVPrecondition) {
		return ErrDAVConflict
	}
	if errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrDAVForbidden) || errors.Is(err, ErrDAVConflict) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return ErrDAVUploadPending
}

func (client *Client) reconcileDAVUploadRecoveryMove(userID, loginName string, password []byte,
	input davUploadInput) (DAVUploadResult, error) {
	result, classified, resolved := client.resolveDAVUploadMove(userID, loginName, password, input)
	if resolved {
		return result, nil
	}
	if classified != nil {
		return DAVUploadResult{}, classified
	}
	return DAVUploadResult{}, ErrDAVUploadPending
}

func davUploadMoveOutcomeAmbiguous(err error) bool {
	return errors.Is(err, ErrDAVUnavailable) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func validateDAVUploadInput(client *Client, userID, loginName string, password []byte,
	request DAVUploadRequest) (davUploadInput, error) {
	if client == nil || client.baseURL == nil || client.httpClient == nil ||
		validateIdentifier(userID, 512) != nil || validateIdentifier(loginName, 512) != nil ||
		len(password) < 16 || len(password) > 4096 || request.Content == nil || request.ContentLength < 0 {
		return davUploadInput{}, ErrInvalidResponse
	}
	parent, err := canonicalDAVUploadPath(request.ParentPath)
	if err != nil {
		return davUploadInput{}, ErrInvalidResponse
	}
	final, err := canonicalDAVUploadPath(request.FinalPath)
	if err != nil || final == "/" || !isDAVUploadDirectChild(parent, final) ||
		isDAVUploadReservedPath(parent) || strings.HasPrefix(path.Base(final), davUploadStagingPrefix) {
		return davUploadInput{}, ErrInvalidResponse
	}
	stagingSuffix, err := normalizeDAVUploadStagingSuffix(request.StagingSuffix)
	if err != nil {
		return davUploadInput{}, ErrInvalidResponse
	}
	staging, err := canonicalDAVUploadPath(request.StagingPath)
	if err != nil || staging == "/" || final == staging || !isDAVUploadDirectChild(parent, staging) ||
		!isDAVUploadStagingName(path.Base(staging), stagingSuffix) {
		return davUploadInput{}, ErrInvalidResponse
	}
	mediaType, err := normalizeDAVUploadMediaType(request.MediaType)
	if err != nil {
		return davUploadInput{}, ErrInvalidResponse
	}
	digest, err := normalizeDAVUploadSHA256(request.SHA256)
	if err != nil {
		return davUploadInput{}, ErrInvalidResponse
	}
	return davUploadInput{
		parentPath: parent, finalPath: final, stagingPath: staging, content: request.Content,
		length: request.ContentLength, mediaType: mediaType, sha256: digest,
	}, nil
}

func canonicalDAVUploadPath(value string) (string, error) {
	canonical, err := NormalizeDAVPath(value)
	if err != nil || canonical != value || strings.ContainsAny(canonical, "%?#") {
		return "", ErrInvalidResponse
	}
	return canonical, nil
}

func isDAVUploadDirectChild(parentPath, childPath string) bool {
	return path.Dir(childPath) == parentPath
}

// DAVUploadStagingName derives the only permitted current staging basename for
// one canonical final path, an opaque server-generated token, and a canonical
// safe suffix selected from the resolved image descriptor. Keeping that suffix
// on staging lets DAV servers infer getcontenttype without constraining the
// user's final filename to have an extension.
func DAVUploadStagingName(finalPath, token, stagingSuffix string) (string, error) {
	final, err := canonicalDAVUploadPath(finalPath)
	if err != nil || final == "/" || isDAVUploadReservedPath(path.Dir(final)) ||
		strings.HasPrefix(path.Base(final), davUploadStagingPrefix) {
		return "", ErrInvalidResponse
	}
	suffix, err := normalizeDAVUploadStagingSuffix(stagingSuffix)
	if err != nil || !validDAVUploadStagingToken(token) {
		return "", ErrInvalidResponse
	}
	return davUploadStagingPrefix + token + suffix, nil
}

// DAVLegacyUploadStagingName derives the exact unsuffixed staging basename
// used before suffix-bearing ordinary uploads. It is used only for recovery
// fencing, never for fresh publication.
func DAVLegacyUploadStagingName(token string) (string, error) {
	if !validDAVUploadStagingToken(token) {
		return "", ErrInvalidResponse
	}
	return davUploadStagingPrefix + token, nil
}

func isDAVUploadStagingName(name, stagingSuffix string) bool {
	suffix, err := normalizeDAVUploadStagingSuffix(stagingSuffix)
	if err != nil || !strings.HasPrefix(name, davUploadStagingPrefix) || !strings.HasSuffix(name, suffix) {
		return false
	}
	token := strings.TrimSuffix(strings.TrimPrefix(name, davUploadStagingPrefix), suffix)
	return validDAVUploadStagingToken(token)
}

func isDAVLegacyUploadStagingName(name string) bool {
	token := strings.TrimPrefix(name, davUploadStagingPrefix)
	return token != name && validDAVUploadStagingToken(token)
}

func normalizeDAVUploadStagingSuffix(value string) (string, error) {
	if value == "" || value != strings.TrimSpace(value) || len(value) < 2 ||
		len(value) > davUploadStagingExtensionMaximumBytes || value[0] != '.' {
		return "", ErrInvalidResponse
	}
	for _, character := range value[1:] {
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') {
			return "", ErrInvalidResponse
		}
	}
	return value, nil
}

func validDAVUploadStagingToken(token string) bool {
	if len(token) < davUploadStagingTokenMinimumCharacters || len(token) > davUploadStagingTokenMaximumCharacters {
		return false
	}
	for _, character := range token {
		if (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') &&
			(character < '0' || character > '9') && character != '-' && character != '_' {
			return false
		}
	}
	return true
}

func isDAVUploadReservedPath(value string) bool {
	for _, segment := range strings.Split(strings.TrimPrefix(value, "/"), "/") {
		if strings.HasPrefix(segment, davUploadStagingPrefix) {
			return true
		}
	}
	return false
}

func normalizeDAVUploadMediaType(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 255 || strings.ContainsAny(value, "\r\n") {
		return "", ErrInvalidResponse
	}
	mediaType, parameters, err := mime.ParseMediaType(strings.ToLower(value))
	if err != nil || len(parameters) != 0 || !strings.Contains(mediaType, "/") || strings.Contains(mediaType, "*") {
		return "", ErrInvalidResponse
	}
	return mediaType, nil
}

func normalizeDAVUploadSHA256(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "", nil
	}
	if len(value) != sha256.Size*2 {
		return "", ErrInvalidResponse
	}
	if _, err := hex.DecodeString(value); err != nil {
		return "", ErrInvalidResponse
	}
	return value, nil
}

func davUploadMayCreateChild(permissions string) bool {
	return strings.Contains(strings.ToUpper(permissions), "C")
}

func (client *Client) propfindDAVUploadObject(ctx context.Context, userID, loginName string, password []byte,
	requestedPath string) (davUploadObject, error) {
	target := client.davUploadURL(userID, requestedPath)
	request, err := http.NewRequestWithContext(ctx, "PROPFIND", target.String(), strings.NewReader(davUploadPropfindBody))
	if err != nil {
		return davUploadObject{}, ErrDAVUnavailable
	}
	client.setAuthenticatedHeaders(request, loginName, password)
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
		return davUploadObject{}, ErrDAVUnavailable
	}
	document, err := io.ReadAll(io.LimitReader(response.Body, maxDAVResponseBytes+1))
	if err != nil || len(document) > maxDAVResponseBytes {
		return davUploadObject{}, ErrInvalidResponse
	}
	return client.parseDAVUploadObject(document, response.Header.Get("X-Hash"), userID, requestedPath)
}

func (client *Client) parseDAVUploadObject(document []byte, xHash, userID, requestedPath string) (davUploadObject, error) {
	var multistatus davUploadMultistatus
	decoder := xml.NewDecoder(bytes.NewReader(document))
	decoder.Strict = true
	if err := decoder.Decode(&multistatus); err != nil || len(multistatus.Responses) != 1 {
		return davUploadObject{}, ErrInvalidResponse
	}
	davRoot := client.endpoint("remote.php", "dav", "files", userID)
	response := multistatus.Responses[0]
	resolvedPath, err := client.resolveDAVHref(response.Href, davRoot, requestedPath)
	if err != nil || resolvedPath != requestedPath {
		return davUploadObject{}, ErrInvalidResponse
	}
	object := davUploadObject{entry: DAVEntry{Path: resolvedPath, Name: path.Base(resolvedPath)}}
	if resolvedPath == "/" {
		object.entry.Name = "/"
	}
	sawSuccess := false
	for _, propstat := range response.Propstats {
		if !strings.Contains(propstat.Status, " 200 ") {
			continue
		}
		sawSuccess = true
		property := davProperty{
			ResourceType: propstat.Prop.ResourceType, ETag: propstat.Prop.ETag,
			ContentLength: propstat.Prop.ContentLength, ContentType: propstat.Prop.ContentType,
			FileID: propstat.Prop.FileID, Permissions: propstat.Prop.Permissions,
		}
		if err := mergeDAVProperty(&object.entry, property); err != nil {
			return davUploadObject{}, ErrInvalidResponse
		}
		checksums, err := boundedDAVText(propstat.Prop.Checksums, 4096)
		if err != nil {
			return davUploadObject{}, ErrInvalidResponse
		}
		if checksums != "" {
			if object.checksums != "" && object.checksums != checksums {
				return davUploadObject{}, ErrInvalidResponse
			}
			object.checksums = checksums
		}
	}
	if !sawSuccess {
		return davUploadObject{}, ErrInvalidResponse
	}
	xHash, err = boundedDAVText(xHash, 4096)
	if err != nil {
		return davUploadObject{}, ErrInvalidResponse
	}
	object.xHash = xHash
	return object, nil
}

func (client *Client) putDAVUploadObject(ctx context.Context, userID, loginName string, password []byte,
	input davUploadInput, reader *davUploadReader) error {
	target := client.davUploadURL(userID, input.stagingPath)
	body := io.Reader(reader)
	if input.length == 0 {
		body = http.NoBody
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, target.String(), body)
	if err != nil {
		return ErrDAVUnavailable
	}
	request.ContentLength = input.length
	client.setAuthenticatedHeaders(request, loginName, password)
	request.Header.Set("Content-Type", input.mediaType)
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
		// A unique staging path must be newly created. 204 means a pre-existing
		// staging object was overwritten, so it is never a safe success.
		return ErrDAVConflict
	default:
		return ErrDAVUnavailable
	}
}

func validateDAVUploadRecoveryInput(client *Client, userID, loginName string, password []byte,
	request DAVUploadRecoveryRequest) (davUploadInput, error) {
	if client == nil || client.baseURL == nil || client.httpClient == nil ||
		validateIdentifier(userID, 512) != nil || validateIdentifier(loginName, 512) != nil ||
		len(password) < 16 || len(password) > 4096 || request.ContentLength < 0 {
		return davUploadInput{}, ErrInvalidResponse
	}
	parent, err := canonicalDAVUploadPath(request.ParentPath)
	if err != nil {
		return davUploadInput{}, ErrInvalidResponse
	}
	final, err := canonicalDAVUploadPath(request.FinalPath)
	if err != nil || final == "/" || !isDAVUploadDirectChild(parent, final) ||
		isDAVUploadReservedPath(parent) || strings.HasPrefix(path.Base(final), davUploadStagingPrefix) {
		return davUploadInput{}, ErrInvalidResponse
	}
	stagingSuffix, err := normalizeDAVUploadStagingSuffix(request.StagingSuffix)
	if err != nil {
		return davUploadInput{}, ErrInvalidResponse
	}
	staging, err := canonicalDAVUploadPath(request.StagingPath)
	if err != nil || staging == "/" || final == staging || !isDAVUploadDirectChild(parent, staging) ||
		!isDAVUploadStagingName(path.Base(staging), stagingSuffix) {
		return davUploadInput{}, ErrInvalidResponse
	}
	mediaType, err := normalizeDAVUploadMediaType(request.MediaType)
	if err != nil {
		return davUploadInput{}, ErrInvalidResponse
	}
	digest, err := normalizeDAVUploadSHA256(request.SHA256)
	if err != nil {
		return davUploadInput{}, ErrInvalidResponse
	}
	return davUploadInput{
		parentPath: parent, finalPath: final, stagingPath: staging,
		length: request.ContentLength, mediaType: mediaType, sha256: digest,
	}, nil
}

func validateDAVLegacyUploadRecoveryInput(client *Client, userID, loginName string, password []byte,
	request DAVLegacyUploadRecoveryRequest) (davUploadInput, error) {
	if client == nil || client.baseURL == nil || client.httpClient == nil ||
		validateIdentifier(userID, 512) != nil || validateIdentifier(loginName, 512) != nil ||
		len(password) < 16 || len(password) > 4096 || request.ContentLength < 0 {
		return davUploadInput{}, ErrInvalidResponse
	}
	parent, err := canonicalDAVUploadPath(request.ParentPath)
	if err != nil {
		return davUploadInput{}, ErrInvalidResponse
	}
	final, err := canonicalDAVUploadPath(request.FinalPath)
	if err != nil || final == "/" || !isDAVUploadDirectChild(parent, final) ||
		isDAVUploadReservedPath(parent) || strings.HasPrefix(path.Base(final), davUploadStagingPrefix) {
		return davUploadInput{}, ErrInvalidResponse
	}
	staging, err := canonicalDAVUploadPath(request.StagingPath)
	if err != nil || staging == "/" || final == staging || !isDAVUploadDirectChild(parent, staging) ||
		!isDAVLegacyUploadStagingName(path.Base(staging)) {
		return davUploadInput{}, ErrInvalidResponse
	}
	mediaType, err := normalizeDAVUploadMediaType(request.MediaType)
	if err != nil {
		return davUploadInput{}, ErrInvalidResponse
	}
	digest, err := normalizeDAVUploadSHA256(request.SHA256)
	if err != nil {
		return davUploadInput{}, ErrInvalidResponse
	}
	return davUploadInput{
		parentPath: parent, finalPath: final, stagingPath: staging,
		length: request.ContentLength, mediaType: mediaType, sha256: digest,
	}, nil
}

func (client *Client) moveDAVUploadObject(ctx context.Context, userID, loginName string, password []byte,
	stagingPath, finalPath string) error {
	source := client.davUploadURL(userID, stagingPath)
	destination := client.davUploadURL(userID, finalPath)
	request, err := http.NewRequestWithContext(ctx, "MOVE", source.String(), http.NoBody)
	if err != nil {
		return ErrDAVUnavailable
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	request.Header.Set("Destination", destination.String())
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
		return ErrDAVUnavailable
	}
}

func (client *Client) completeDAVUploadMove(ctx context.Context, userID, loginName string, password []byte,
	input davUploadInput) (DAVUploadResult, error) {
	final, err := client.propfindDAVUploadObject(ctx, userID, loginName, password, input.finalPath)
	if err != nil {
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify, err)
	}
	if err := verifyDAVUploadObject(final, input); err != nil {
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify, err)
	}
	if _, err := client.propfindDAVUploadObject(ctx, userID, loginName, password, input.stagingPath); !errors.Is(err, ErrDAVNotFound) {
		if err == nil {
			return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveStagingVerify, ErrDAVUploadPending)
		}
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveStagingVerify, err)
	}
	return davUploadResult(final.entry), nil
}

// resolveDAVUploadMove is deliberately called with a fresh bounded background
// context after a timeout, transport failure, or failed post-MOVE verification.
// It never reissues MOVE. Only an exact final and absent staging object is
// success; any differing final is a conflict; all other states remain pending.
func (client *Client) resolveDAVUploadMove(userID, loginName string, password []byte,
	input davUploadInput) (DAVUploadResult, error, bool) {
	cleanupContext, cancel := context.WithTimeout(context.Background(), davUploadCleanupTimeout)
	defer cancel()
	final, finalErr := client.propfindDAVUploadObject(cleanupContext, userID, loginName, password, input.finalPath)
	if finalErr == nil {
		if err := verifyDAVUploadObject(final, input); err != nil {
			return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify, ErrDAVConflict), false
		}
		_, stagingErr := client.propfindDAVUploadObject(cleanupContext, userID, loginName, password, input.stagingPath)
		if errors.Is(stagingErr, ErrDAVNotFound) {
			return davUploadResult(final.entry), nil, true
		}
		if stagingErr != nil {
			return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveStagingVerify, stagingErr), false
		}
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveStagingVerify, ErrDAVUploadPending), false
	}
	if !errors.Is(finalErr, ErrDAVNotFound) {
		if errors.Is(finalErr, ErrUnauthorized) || errors.Is(finalErr, ErrDAVForbidden) {
			return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify, finalErr), false
		}
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveFinalVerify, ErrDAVUploadPending), false
	}
	_, stagingErr := client.propfindDAVUploadObject(cleanupContext, userID, loginName, password, input.stagingPath)
	if stagingErr == nil || errors.Is(stagingErr, ErrDAVNotFound) {
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveStagingVerify, ErrDAVUploadPending), false
	}
	if errors.Is(stagingErr, ErrUnauthorized) || errors.Is(stagingErr, ErrDAVForbidden) {
		return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveStagingVerify, stagingErr), false
	}
	return DAVUploadResult{}, wrapDAVUploadError(DAVUploadStagePostMoveStagingVerify, ErrDAVUploadPending), false
}

func verifyDAVUploadObject(object davUploadObject, input davUploadInput) error {
	if object.entry.IsCollection || object.entry.ContentLength == nil || *object.entry.ContentLength != input.length ||
		object.entry.MediaType != input.mediaType {
		return ErrDAVPrecondition
	}
	if input.sha256 == "" {
		return nil
	}
	for _, source := range []string{object.xHash, object.checksums} {
		if value, present := davUploadSHA256(source); present {
			if value != input.sha256 {
				return ErrDAVPrecondition
			}
		}
	}
	// Nextcloud does not guarantee that oc:checksums or X-Hash exists or carries
	// SHA-256. The locally verified streaming digest is authoritative for input;
	// a server-advertised SHA-256, when present, is an additional assertion.
	return nil
}

// verifyDAVUploadStagingObject preserves strict staging verification for the
// current suffixed format. Legacy extensionless staging may be reported as
// application/octet-stream by Nextcloud; it is permitted only during the
// explicit legacy fence and is still bound by length/hash checks before the
// final object is strictly verified after MOVE.
func verifyDAVUploadStagingObject(object davUploadObject, input davUploadInput, legacy bool) error {
	if legacy && object.entry.MediaType == "application/octet-stream" {
		input.mediaType = object.entry.MediaType
	}
	return verifyDAVUploadObject(object, input)
}

func davUploadSHA256(value string) (string, bool) {
	for _, token := range strings.FieldsFunc(value, func(character rune) bool {
		return unicode.IsSpace(character) || character == ',' || character == ';'
	}) {
		lower := strings.ToLower(strings.Trim(strings.TrimSpace(token), `"'`))
		for _, prefix := range []string{"sha256:", "sha256=", "sha-256:", "sha-256="} {
			if !strings.HasPrefix(lower, prefix) {
				continue
			}
			digest := strings.Trim(strings.TrimPrefix(lower, prefix), `"'`)
			if len(digest) != sha256.Size*2 {
				return "", true
			}
			if _, err := hex.DecodeString(digest); err != nil {
				return "", true
			}
			return digest, true
		}
	}
	return "", false
}

func davUploadResult(entry DAVEntry) DAVUploadResult {
	etag := entry.ETag
	if !validStrongDAVETag(etag) {
		etag = ""
	}
	return DAVUploadResult{
		Path: entry.Path, ETag: etag, FileID: entry.FileID,
		ContentLength: *entry.ContentLength, MediaType: entry.MediaType,
	}
}

func (client *Client) finishDAVUploadFailure(userID, loginName string, password []byte,
	stagingPath string, stagingMayExist bool, original error) error {
	if !stagingMayExist {
		return original
	}
	if cleanupErr := client.deleteDAVUploadStaging(userID, loginName, password, stagingPath); cleanupErr != nil {
		return errors.Join(original, cleanupErr)
	}
	return original
}

func (client *Client) deleteDAVUploadStaging(userID, loginName string, password []byte, stagingPath string) error {
	context, cancel := context.WithTimeout(context.Background(), davUploadCleanupTimeout)
	defer cancel()
	target := client.davUploadURL(userID, stagingPath)
	request, err := http.NewRequestWithContext(context, http.MethodDelete, target.String(), http.NoBody)
	if err != nil {
		return ErrDAVCleanupAmbiguous
	}
	client.setAuthenticatedHeaders(request, loginName, password)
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

func (client *Client) davUploadURL(userID, relativePath string) *url.URL {
	davRoot := client.endpoint("remote.php", "dav", "files", userID)
	target := *davRoot
	target.Path = strings.TrimSuffix(davRoot.Path, "/") + relativePath
	target.RawPath = ""
	target.RawQuery = ""
	target.Fragment = ""
	return &target
}

func (client *Client) davUploadHTTPClient() *http.Client {
	copy := *client.httpClient
	// The caller's upload context is the sole whole-operation deadline. The
	// ordinary metadata-client timeout is intentionally short and would abort a
	// valid bounded photo stream before BrowserUploadTimeout.
	copy.Timeout = 0
	// DAV mutations never follow a server-selected redirect. That avoids
	// changing the authenticated request target or a MOVE destination after the
	// caller has already supplied canonical user-files paths.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &copy
}

func (client *Client) discardDAVUploadBody(body io.Reader) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxDAVResponseBytes))
}

func davUploadTransportError(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.DeadlineExceeded
	}
	return ErrDAVUnavailable
}

type davUploadReader struct {
	reader    io.Reader
	remaining int64
	read      int64
	hash      io.Writer
}

func (reader *davUploadReader) Read(buffer []byte) (int, error) {
	if reader.remaining == 0 {
		return 0, io.EOF
	}
	if int64(len(buffer)) > reader.remaining {
		buffer = buffer[:reader.remaining]
	}
	count, err := reader.reader.Read(buffer)
	if count < 0 || int64(count) > reader.remaining {
		return 0, ErrInvalidResponse
	}
	if count > 0 {
		reader.remaining -= int64(count)
		reader.read += int64(count)
		if reader.hash != nil {
			if _, hashErr := reader.hash.Write(buffer[:count]); hashErr != nil {
				return 0, ErrInvalidResponse
			}
		}
	}
	if reader.remaining > 0 && err == io.EOF {
		return count, io.ErrUnexpectedEOF
	}
	return count, err
}

func (reader *davUploadReader) verify(expectedSHA256 string) error {
	if reader.remaining != 0 || reader.read < 0 {
		return ErrDAVPrecondition
	}
	if expectedSHA256 == "" {
		return nil
	}
	hash, ok := reader.hash.(interface{ Sum([]byte) []byte })
	if !ok {
		return ErrInvalidResponse
	}
	if hex.EncodeToString(hash.Sum(nil)) != expectedSHA256 {
		return ErrDAVPrecondition
	}
	return nil
}
