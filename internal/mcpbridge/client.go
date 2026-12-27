package mcpbridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
)

const (
	maxRequestBytes   = 512 << 10
	maxResponseBytes  = 4 << 20
	maxImageBytes     = 4 << 20
	maxImageDimension = 2560
)

var (
	errUnsupportedOperation = errors.New("analysis operation is not supported")
	errInvalidRequest       = errors.New("analysis request is invalid")
	errRequestFailed        = errors.New("analysis request could not be completed")
	errInvalidResponse      = errors.New("analysis endpoint returned an invalid response")
)

var analysisOperations = map[string]struct{}{
	"context": {}, "assets": {}, "create_run": {}, "get_run": {}, "manifest": {},
	"claim": {}, "renew": {}, "release": {}, "input": {}, "submit": {},
	"results": {}, "search": {}, "cancel": {},
}

// endpointError contains only an HTTP status and a strictly filtered API code.
type endpointError struct {
	Status int
	Code   string
}

func (err endpointError) Error() string {
	if safeErrorCode(err.Code) {
		return fmt.Sprintf("analysis endpoint returned HTTP %d (%s)", err.Status, err.Code)
	}
	return fmt.Sprintf("analysis endpoint returned HTTP %d", err.Status)
}

// Client talks only to the configured Gallery analysis endpoint.
type Client struct {
	connection Connection
	endpoint   *url.URL
	http       *http.Client
}

// NewClient validates a private connection before creating a bounded HTTP client.
func NewClient(connection Connection) (*Client, error) {
	if err := validateConnection(connection); err != nil {
		return nil, errInvalidConnection
	}
	endpoint, err := endpointRoot(connection.Endpoint)
	if err != nil {
		return nil, errInvalidConnection
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   4,
		MaxConnsPerHost:       4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &Client{connection: connection, endpoint: endpoint, http: client}, nil
}

// Call invokes one closed analysis operation. Errors never contain response
// bodies, request credentials, endpoint strings, or operating-system details.
func (client *Client) Call(ctx context.Context, operation string, input, output any) error {
	if client == nil || client.http == nil || client.endpoint == nil {
		return errInvalidConnection
	}
	if _, ok := analysisOperations[operation]; !ok {
		return errUnsupportedOperation
	}
	if ctx == nil || input == nil || output == nil {
		return errInvalidRequest
	}
	if !client.connection.ExpiresAt.After(time.Now()) {
		return errConnectionExpired
	}
	requestBody, err := json.Marshal(input)
	if err != nil || len(requestBody) > maxRequestBytes {
		return errInvalidRequest
	}
	requestURL := *client.endpoint
	requestURL.Path = "/api/v1/analysis/" + operation
	requestURL.RawPath = ""
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL.String(), bytes.NewReader(requestBody))
	if err != nil {
		return errRequestFailed
	}
	request.Header.Set("Content-Type", "application/json")
	if operation == "input" {
		request.Header.Set("Accept", "image/jpeg")
	} else {
		request.Header.Set("Accept", "application/json")
	}
	request.Header.Set("Authorization", "Bearer "+client.connection.Token)
	response, err := client.http.Do(request)
	if err != nil {
		return errRequestFailed
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return apiError(response)
	}
	if operation == "input" {
		return client.decodeImageResponse(response, requestBody, output)
	}
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return errInvalidResponse
	}
	body, err := readBounded(response.Body, maxResponseBytes)
	if err != nil || decodeJSONObject(body, output) != nil {
		return errInvalidResponse
	}
	return nil
}

func (client *Client) decodeImageResponse(response *http.Response, requestBody []byte, output any) error {
	var wanted analysis.InputRequest
	if json.Unmarshal(requestBody, &wanted) != nil || !analysis.ValidUUID(wanted.ItemID) || !isSHA256(wanted.InputSHA256) {
		return errInvalidRequest
	}
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || mediaType != "image/jpeg" {
		return errInvalidResponse
	}
	body, err := readBounded(response.Body, maxImageBytes)
	if err != nil || len(body) == 0 || len(body) > maxImageBytes || http.DetectContentType(body) != "image/jpeg" {
		return errInvalidResponse
	}
	headerHash := response.Header.Get("X-Carlina-Input-SHA256")
	if !isSHA256(headerHash) || !strings.EqualFold(headerHash, wanted.InputSHA256) {
		return errInvalidResponse
	}
	actualHash := sha256.Sum256(body)
	if hex.EncodeToString(actualHash[:]) != strings.ToLower(headerHash) {
		return errInvalidResponse
	}
	width, errWidth := strconv.Atoi(response.Header.Get("X-Carlina-Input-Width"))
	height, errHeight := strconv.Atoi(response.Header.Get("X-Carlina-Input-Height"))
	if errWidth != nil || errHeight != nil || width < 1 || height < 1 || width > maxImageDimension || height > maxImageDimension {
		return errInvalidResponse
	}
	configuration, err := jpeg.DecodeConfig(bytes.NewReader(body))
	if err != nil || configuration.Width != width || configuration.Height != height {
		return errInvalidResponse
	}
	itemID := response.Header.Get("X-Carlina-Item-ID")
	if !analysis.ValidUUID(itemID) || itemID != wanted.ItemID {
		return errInvalidResponse
	}
	decoded := analysis.Image{ItemID: itemID, SHA256: strings.ToLower(headerHash), Width: width, Height: height, Data: body}
	encoded, err := json.Marshal(decoded)
	if err != nil || decodeJSONObject(encoded, output) != nil {
		return errInvalidResponse
	}
	if imageOutput, ok := output.(*analysis.Image); ok {
		imageOutput.Data = body
	}
	return nil
}

func apiError(response *http.Response) error {
	code := ""
	if response.StatusCode >= http.StatusBadRequest {
		body, err := readBounded(response.Body, maxResponseBytes)
		if err == nil {
			var envelope struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if json.Unmarshal(body, &envelope) == nil && safeErrorCode(envelope.Error.Code) {
				code = envelope.Error.Code
			}
		}
	}
	if response.StatusCode >= http.StatusMultipleChoices && response.StatusCode < http.StatusBadRequest {
		code = "redirect_rejected"
	}
	return endpointError{Status: response.StatusCode, Code: code}
}

func readBounded(reader io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errInvalidResponse
	}
	return data, nil
}

func decodeJSONObject(body []byte, output any) error {
	var object map[string]json.RawMessage
	if len(body) == 0 || json.Unmarshal(body, &object) != nil || object == nil {
		return errInvalidResponse
	}
	if destination, ok := output.(*map[string]any); ok {
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.UseNumber()
		if err := decoder.Decode(destination); err != nil {
			return errInvalidResponse
		}
		var trailing any
		if err := decoder.Decode(&trailing); err != io.EOF {
			return errInvalidResponse
		}
		return nil
	}
	if err := json.Unmarshal(body, output); err != nil {
		return errInvalidResponse
	}
	return nil
}

func isSHA256(value string) bool {
	if len(value) != 64 || strings.ToLower(value) != value {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func safeErrorCode(value string) bool {
	if len(value) < 1 || len(value) > 64 || value[0] < 'a' || value[0] > 'z' {
		return false
	}
	for _, char := range value[1:] {
		if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '_' {
			return false
		}
	}
	return true
}
