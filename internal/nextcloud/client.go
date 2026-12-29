// Package nextcloud implements Carlina's client for Login Flow v2 and DAV. It
// only connects to the Nextcloud server that an administrator has saved, or
// asks to test.
package nextcloud

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"unicode/utf8"
)

const (
	maxFlowResponseBytes = 64 * 1024
	maxOCSResponseBytes  = 1024 * 1024
	maxDAVResponseBytes  = 64 * 1024
	defaultUserAgent     = "Carlina Gallery/0.1 (Nextcloud connector)"
)

var (
	ErrPending          = errors.New("Nextcloud login is pending")
	ErrUnauthorized     = errors.New("Nextcloud credentials were not accepted")
	ErrInvalidResponse  = errors.New("Nextcloud returned an invalid response")
	ErrUnexpectedServer = errors.New("Nextcloud returned an unexpected server")

	// The answers of a test, besides safedial.ErrRefused.
	ErrCertificate  = errors.New("the server has no valid certificate")
	ErrNotNextcloud = errors.New("the server is not a Nextcloud")
	ErrMaintenance  = errors.New("Nextcloud is in maintenance mode")
)

type RemoteFlow struct {
	LoginURL  string
	PollURL   string
	PollToken []byte
}

type Credentials struct {
	Server      string
	LoginName   string
	AppPassword []byte
}

type Account struct {
	ServerURL    string
	UserID       string
	LoginName    string
	DisplayName  string
	Email        string
	Capabilities map[string]any
}

type Client struct {
	baseURL    *url.URL
	httpClient *http.Client
	// listingClient lets a large folder take its time.
	listingClient *http.Client
	userAgent     string
}

// Version asks the server which Nextcloud it runs. Anybody may ask that.
func (client *Client) Version(ctx context.Context) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, client.endpoint("status.php").String(), http.NoBody)
	if err != nil {
		return "", fmt.Errorf("create Nextcloud status request: %w", err)
	}
	client.setCommonHeaders(request)
	response, err := client.httpClient.Do(request)
	var certificate *tls.CertificateVerificationError
	if errors.As(err, &certificate) {
		return "", ErrCertificate
	}
	if err != nil {
		return "", fmt.Errorf("read Nextcloud status: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode >= http.StatusInternalServerError {
		return "", fmt.Errorf("read Nextcloud status: unexpected HTTP status %d", response.StatusCode)
	}
	var status struct {
		Installed   bool   `json:"installed"`
		Maintenance bool   `json:"maintenance"`
		Version     string `json:"versionstring"`
	}
	if response.StatusCode != http.StatusOK || decodeBoundedJSON(response, maxFlowResponseBytes, &status) != nil ||
		!status.Installed || status.Version == "" {
		return "", ErrNotNextcloud
	}
	if status.Maintenance {
		return "", ErrMaintenance
	}
	return boundedText(status.Version, 100), nil
}

func (client *Client) StartFlow(ctx context.Context) (RemoteFlow, error) {
	endpoint := client.endpoint("index.php", "login", "v2")
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), http.NoBody)
	if err != nil {
		return RemoteFlow{}, fmt.Errorf("create Nextcloud login request: %w", err)
	}
	client.setCommonHeaders(request)
	response, err := client.httpClient.Do(request)
	if err != nil {
		return RemoteFlow{}, fmt.Errorf("start Nextcloud login: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return RemoteFlow{}, fmt.Errorf("start Nextcloud login: unexpected HTTP status %d", response.StatusCode)
	}
	var payload struct {
		Poll struct {
			Token    string `json:"token"`
			Endpoint string `json:"endpoint"`
		} `json:"poll"`
		Login string `json:"login"`
	}
	if err := decodeBoundedJSON(response, maxFlowResponseBytes, &payload); err != nil {
		return RemoteFlow{}, fmt.Errorf("start Nextcloud login: %w", err)
	}
	if len(payload.Poll.Token) < 32 || len(payload.Poll.Token) > 4096 ||
		len(payload.Login) < 8 || len(payload.Login) > 4096 ||
		len(payload.Poll.Endpoint) < 8 || len(payload.Poll.Endpoint) > 4096 {
		return RemoteFlow{}, ErrInvalidResponse
	}
	loginURL, err := client.validateReturnedURL(payload.Login)
	if err != nil {
		return RemoteFlow{}, err
	}
	pollURL, err := client.validateReturnedURL(payload.Poll.Endpoint)
	if err != nil {
		return RemoteFlow{}, err
	}
	return RemoteFlow{
		LoginURL: loginURL.String(), PollURL: pollURL.String(),
		PollToken: []byte(payload.Poll.Token),
	}, nil
}

func (client *Client) Poll(ctx context.Context, pollURL string, pollToken []byte) (Credentials, error) {
	endpoint, err := client.validateReturnedURL(pollURL)
	if err != nil {
		return Credentials{}, err
	}
	if len(pollToken) < 32 || len(pollToken) > 4096 || !utf8.Valid(pollToken) {
		return Credentials{}, ErrInvalidResponse
	}
	form := url.Values{"token": []string{string(pollToken)}}.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), strings.NewReader(form))
	if err != nil {
		return Credentials{}, fmt.Errorf("create Nextcloud poll request: %w", err)
	}
	client.setCommonHeaders(request)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := client.httpClient.Do(request)
	if err != nil {
		return Credentials{}, fmt.Errorf("poll Nextcloud login: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxFlowResponseBytes))
		return Credentials{}, ErrPending
	}
	if response.StatusCode != http.StatusOK {
		return Credentials{}, fmt.Errorf("poll Nextcloud login: unexpected HTTP status %d", response.StatusCode)
	}
	var payload struct {
		Server      string `json:"server"`
		LoginName   string `json:"loginName"`
		AppPassword string `json:"appPassword"`
	}
	if err := decodeBoundedJSON(response, maxFlowResponseBytes, &payload); err != nil {
		return Credentials{}, fmt.Errorf("poll Nextcloud login: %w", err)
	}
	server, err := canonicalURL(payload.Server)
	if err != nil || server.String() != client.baseURL.String() {
		return Credentials{}, ErrUnexpectedServer
	}
	if err := validateIdentifier(payload.LoginName, 512); err != nil || len(payload.AppPassword) < 16 || len(payload.AppPassword) > 4096 {
		return Credentials{}, ErrInvalidResponse
	}
	return Credentials{
		Server: server.String(), LoginName: payload.LoginName,
		AppPassword: []byte(payload.AppPassword),
	}, nil
}

func (client *Client) VerifyAccount(ctx context.Context, credentials Credentials) (Account, error) {
	server, err := canonicalURL(credentials.Server)
	if err != nil || server.String() != client.baseURL.String() {
		return Account{}, ErrUnexpectedServer
	}
	if err := validateIdentifier(credentials.LoginName, 512); err != nil || len(credentials.AppPassword) < 16 || len(credentials.AppPassword) > 4096 {
		return Account{}, ErrInvalidResponse
	}
	user, err := client.currentUser(ctx, credentials.LoginName, credentials.AppPassword)
	if err != nil {
		return Account{}, err
	}
	if err := client.probeDAV(ctx, user.ID, credentials.LoginName, credentials.AppPassword); err != nil {
		return Account{}, err
	}
	capabilities, err := client.capabilities(ctx, credentials.LoginName, credentials.AppPassword)
	if err != nil {
		return Account{}, err
	}
	return Account{
		ServerURL: client.baseURL.String(), UserID: user.ID, LoginName: credentials.LoginName,
		DisplayName: user.DisplayName, Email: user.Email, Capabilities: capabilities,
	}, nil
}

func (client *Client) DeleteAppPassword(ctx context.Context, loginName string, appPassword []byte) error {
	if err := validateIdentifier(loginName, 512); err != nil || len(appPassword) < 16 || len(appPassword) > 4096 {
		return ErrInvalidResponse
	}
	endpoint := client.endpoint("ocs", "v2.php", "core", "apppassword")
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint.String(), http.NoBody)
	if err != nil {
		return fmt.Errorf("create Nextcloud app-password deletion request: %w", err)
	}
	client.setAuthenticatedHeaders(request, loginName, appPassword)
	response, err := client.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("delete Nextcloud app password: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxFlowResponseBytes))
		return ErrUnauthorized
	}
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxFlowResponseBytes))
		return fmt.Errorf("delete Nextcloud app password: unexpected HTTP status %d", response.StatusCode)
	}
	var envelope ocsEnvelope
	if err := decodeBoundedJSON(response, maxFlowResponseBytes, &envelope); err != nil {
		return fmt.Errorf("delete Nextcloud app password: %w", err)
	}
	if err := envelope.validate(); err != nil {
		return fmt.Errorf("delete Nextcloud app password: %w", err)
	}
	return nil
}

type currentUser struct {
	ID          string
	DisplayName string
	Email       string
}

func (client *Client) currentUser(ctx context.Context, loginName string, password []byte) (currentUser, error) {
	endpoint := client.endpoint("ocs", "v2.php", "cloud", "user")
	query := endpoint.Query()
	query.Set("format", "json")
	endpoint.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), http.NoBody)
	if err != nil {
		return currentUser{}, fmt.Errorf("create Nextcloud user request: %w", err)
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	response, err := client.httpClient.Do(request)
	if err != nil {
		return currentUser{}, fmt.Errorf("read Nextcloud user: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return currentUser{}, ErrUnauthorized
	}
	if response.StatusCode != http.StatusOK {
		return currentUser{}, fmt.Errorf("read Nextcloud user: unexpected HTTP status %d", response.StatusCode)
	}
	var envelope ocsEnvelope
	if err := decodeBoundedJSON(response, maxOCSResponseBytes, &envelope); err != nil {
		return currentUser{}, fmt.Errorf("read Nextcloud user: %w", err)
	}
	if err := envelope.validate(); err != nil {
		return currentUser{}, err
	}
	var data struct {
		ID           string `json:"id"`
		DisplayName  string `json:"displayname"`
		DisplayName2 string `json:"display-name"`
		Email        string `json:"email"`
	}
	if err := json.Unmarshal(envelope.OCS.Data, &data); err != nil {
		return currentUser{}, ErrInvalidResponse
	}
	if err := validateIdentifier(data.ID, 512); err != nil {
		return currentUser{}, ErrInvalidResponse
	}
	displayName := strings.TrimSpace(data.DisplayName2)
	if displayName == "" {
		displayName = strings.TrimSpace(data.DisplayName)
	}
	if len(displayName) > 200 {
		displayName = displayName[:200]
	}
	email := strings.TrimSpace(data.Email)
	if len(email) > 320 {
		email = ""
	}
	return currentUser{ID: data.ID, DisplayName: displayName, Email: email}, nil
}

// KeepsDeletedFiles asks the server whether it has a trash at this moment. An
// administrator can switch the app for that off at any time, and then a DELETE is
// for good.
func (client *Client) KeepsDeletedFiles(ctx context.Context, loginName string, password []byte) (bool, error) {
	capabilities, err := client.capabilities(ctx, loginName, password)
	if err != nil {
		return false, err
	}
	files, _ := capabilities["files"].(map[string]any)
	keeps, _ := files["undelete"].(bool)
	return keeps, nil
}

func (client *Client) capabilities(ctx context.Context, loginName string, password []byte) (map[string]any, error) {
	endpoint := client.endpoint("ocs", "v2.php", "cloud", "capabilities")
	query := endpoint.Query()
	query.Set("format", "json")
	endpoint.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("create Nextcloud capabilities request: %w", err)
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	response, err := client.httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("read Nextcloud capabilities: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		return nil, ErrUnauthorized
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read Nextcloud capabilities: unexpected HTTP status %d", response.StatusCode)
	}
	var envelope ocsEnvelope
	if err := decodeBoundedJSON(response, maxOCSResponseBytes, &envelope); err != nil {
		return nil, fmt.Errorf("read Nextcloud capabilities: %w", err)
	}
	if err := envelope.validate(); err != nil {
		return nil, err
	}
	var data struct {
		Version struct {
			Major   int    `json:"major"`
			Minor   int    `json:"minor"`
			Micro   int    `json:"micro"`
			String  string `json:"string"`
			Edition string `json:"edition"`
		} `json:"version"`
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(envelope.OCS.Data, &data); err != nil {
		return nil, ErrInvalidResponse
	}
	summary := map[string]any{
		"version": map[string]any{
			"major": data.Version.Major, "minor": data.Version.Minor, "micro": data.Version.Micro,
			"string": boundedText(data.Version.String, 100), "edition": boundedText(data.Version.Edition, 100),
		},
	}
	// Keep the persisted connector projection closed. Nextcloud capability
	// documents contain server/app-specific data (and can grow over time), but
	// source mutation needs only these two explicit booleans. Missing or
	// malformed values fail closed rather than being retained as raw JSON.
	summary["files"] = map[string]any{
		"undelete":          nextcloudCapabilityBool(data.Capabilities, "files.undelete"),
		"delete_from_trash": nextcloudCapabilityBool(data.Capabilities, "files.delete_from_trash"),
	}
	return summary, nil
}

func nextcloudCapabilityBool(capabilities map[string]json.RawMessage, dotted string) bool {
	if raw, ok := capabilities[dotted]; ok {
		var value bool
		return json.Unmarshal(raw, &value) == nil && value
	}
	parts := strings.Split(dotted, ".")
	current := capabilities
	for index, part := range parts {
		raw, ok := current[part]
		if !ok {
			return false
		}
		if index == len(parts)-1 {
			var value bool
			return json.Unmarshal(raw, &value) == nil && value
		}
		var nested map[string]json.RawMessage
		if json.Unmarshal(raw, &nested) != nil || nested == nil {
			return false
		}
		current = nested
	}
	return false
}

func (client *Client) probeDAV(ctx context.Context, userID, loginName string, password []byte) error {
	if err := validateIdentifier(userID, 512); err != nil {
		return ErrInvalidResponse
	}
	endpoint := client.endpoint("remote.php", "dav", "files", userID)
	body := bytes.NewBufferString(`<?xml version="1.0" encoding="UTF-8"?><d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/></d:prop></d:propfind>`)
	request, err := http.NewRequestWithContext(ctx, "PROPFIND", endpoint.String(), body)
	if err != nil {
		return fmt.Errorf("create Nextcloud DAV request: %w", err)
	}
	client.setAuthenticatedHeaders(request, loginName, password)
	request.Header.Set("Content-Type", "application/xml; charset=utf-8")
	request.Header.Set("Depth", "0")
	response, err := client.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("probe Nextcloud DAV: %w", err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxDAVResponseBytes))
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return ErrUnauthorized
	}
	if response.StatusCode != http.StatusMultiStatus {
		return fmt.Errorf("probe Nextcloud DAV: unexpected HTTP status %d", response.StatusCode)
	}
	return nil
}

type ocsEnvelope struct {
	OCS struct {
		Meta struct {
			Status     string `json:"status"`
			StatusCode int    `json:"statuscode"`
			Message    string `json:"message"`
		} `json:"meta"`
		Data json.RawMessage `json:"data"`
	} `json:"ocs"`
}

func (envelope ocsEnvelope) validate() error {
	if strings.ToLower(envelope.OCS.Meta.Status) != "ok" ||
		(envelope.OCS.Meta.StatusCode != 100 && envelope.OCS.Meta.StatusCode != 200) ||
		len(envelope.OCS.Data) == 0 || bytes.Equal(envelope.OCS.Data, []byte("null")) {
		return ErrInvalidResponse
	}
	return nil
}

func (client *Client) endpoint(segments ...string) *url.URL {
	copy := *client.baseURL
	items := []string{copy.Path}
	items = append(items, segments...)
	copy.Path = path.Join(items...)
	if !strings.HasPrefix(copy.Path, "/") {
		copy.Path = "/" + copy.Path
	}
	copy.RawPath = ""
	copy.RawQuery = ""
	copy.Fragment = ""
	return &copy
}

func (client *Client) validateReturnedURL(raw string) (*url.URL, error) {
	parsed, err := canonicalURL(raw)
	if err != nil || !client.sameServerURL(parsed) {
		return nil, ErrUnexpectedServer
	}
	if !client.withinBasePath(parsed) {
		return nil, ErrUnexpectedServer
	}
	return parsed, nil
}

func (client *Client) withinBasePath(candidate *url.URL) bool {
	if !client.sameServerURL(candidate) {
		return false
	}
	basePath := strings.TrimSuffix(client.baseURL.Path, "/")
	return basePath == "" || candidate.Path == basePath || strings.HasPrefix(candidate.Path, basePath+"/")
}

func (client *Client) sameServerURL(candidate *url.URL) bool {
	if client == nil || client.baseURL == nil || candidate == nil {
		return false
	}
	return strings.EqualFold(client.baseURL.Scheme, candidate.Scheme) &&
		strings.EqualFold(client.baseURL.Host, candidate.Host) && candidate.User == nil
}

func canonicalURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("URL must be absolute http(s) without credentials, query, or fragment")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	if (parsed.Scheme == "https" && parsed.Port() == "443") || (parsed.Scheme == "http" && parsed.Port() == "80") {
		parsed.Host = parsed.Hostname()
		if strings.Contains(parsed.Host, ":") {
			parsed.Host = "[" + parsed.Host + "]"
		}
	}
	parsed.Path = strings.TrimSuffix(path.Clean("/"+parsed.Path), "/")
	if parsed.Path == "." || parsed.Path == "/" {
		parsed.Path = ""
	}
	parsed.RawPath = ""
	return parsed, nil
}

func decodeBoundedJSON(response *http.Response, maximum int64, target any) error {
	if contentType := response.Header.Get("Content-Type"); contentType != "" {
		mediaType, _, err := mime.ParseMediaType(contentType)
		if err != nil || (mediaType != "application/json" && !strings.HasSuffix(mediaType, "+json")) {
			return ErrInvalidResponse
		}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maximum+1))
	if err != nil {
		return fmt.Errorf("read bounded JSON: %w", err)
	}
	if int64(len(data)) > maximum {
		return ErrInvalidResponse
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(target); err != nil {
		return ErrInvalidResponse
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return ErrInvalidResponse
	}
	return nil
}

func (client *Client) setCommonHeaders(request *http.Request) {
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", client.userAgent)
}

func (client *Client) setAuthenticatedHeaders(request *http.Request, loginName string, password []byte) {
	client.setCommonHeaders(request)
	request.Header.Set("OCS-APIRequest", "true")
	request.SetBasicAuth(loginName, string(password))
}

func validateIdentifier(value string, maximum int) error {
	if value == "" || len(value) > maximum || strings.TrimSpace(value) != value || !utf8.ValidString(value) ||
		strings.ContainsAny(value, "/\\?#\x00\r\n") || value == "." || value == ".." {
		return ErrInvalidResponse
	}
	return nil
}

func boundedText(value string, maximum int) string {
	value = strings.TrimSpace(value)
	if len(value) <= maximum {
		return value
	}
	cut := maximum
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return strings.TrimSpace(value[:cut])
}
