package providers

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	googleCloudScope = "https://www.googleapis.com/auth/cloud-platform"
	googleTokenURI   = "https://oauth2.googleapis.com/token"
)

var googleProjectPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{4,61}[a-z0-9]$`)

type vertexAdapter struct {
	client     *http.Client
	credential vertexCredential
	mutex      sync.Mutex
	token      string
	tokenUntil time.Time
	now        func() time.Time
}

type vertexCredential struct {
	ProjectID    string
	ClientEmail  string
	PrivateKeyID string
	PrivateKey   *rsa.PrivateKey
}

type vertexCredentialFile struct {
	Type         string `json:"type"`
	ProjectID    string `json:"project_id"`
	PrivateKeyID string `json:"private_key_id"`
	PrivateKey   string `json:"private_key"`
	ClientEmail  string `json:"client_email"`
	TokenURI     string `json:"token_uri"`
}

type vertexEmbeddingRequest struct {
	Content struct {
		Role  string            `json:"role"`
		Parts []vertexInputPart `json:"parts"`
	} `json:"content"`
	EmbedContentConfig struct {
		OutputDimensionality int  `json:"outputDimensionality"`
		AutoTruncate         bool `json:"autoTruncate"`
	} `json:"embedContentConfig"`
}

type vertexInputPart struct {
	Text       string            `json:"text,omitempty"`
	InlineData *vertexInlineData `json:"inlineData,omitempty"`
}

type vertexInlineData struct {
	MediaType string `json:"mimeType"`
	Data      string `json:"data"`
}

type vertexEmbeddingResponse struct {
	Embedding struct {
		Values []float32 `json:"values"`
	} `json:"embedding"`
	Truncated bool `json:"truncated"`
}

func newVertexAdapter(config ProviderConfig) (adapter, string, error) {
	credential, err := loadVertexCredential(config.CredentialFile)
	if err != nil {
		return nil, "", err
	}
	return newVertexAdapterForCredential(config, credential)
}

func newVertexAdapterFromMaterial(config ProviderConfig, material []byte) (adapter, string, error) {
	if len(material) < 2 || len(material) > 128<<10 {
		return nil, "", errors.New("Vertex credential material is outside its size bounds")
	}
	credential, err := parseVertexCredential(material)
	if err != nil {
		return nil, "", err
	}
	return newVertexAdapterForCredential(config, credential)
}

func newVertexAdapterForCredential(config ProviderConfig, credential vertexCredential) (adapter, string, error) {
	identity := vertexCredentialIdentity(credential)
	return &vertexAdapter{
		client: newProviderHTTPClient(config.timeout), credential: credential, now: time.Now,
	}, identity, nil
}

func vertexCredentialIdentity(credential vertexCredential) string {
	publicKey := x509.MarshalPKCS1PublicKey(&credential.PrivateKey.PublicKey)
	return privateCredentialIdentity("vertex-service-account",
		[]byte(credential.ProjectID), []byte(credential.ClientEmail),
		[]byte(credential.PrivateKeyID), publicKey)
}

func loadVertexCredential(path string) (vertexCredential, error) {
	contents, err := readProtectedFile(path, 128<<10)
	if err != nil {
		return vertexCredential{}, err
	}
	defer clear(contents)
	return parseVertexCredential(contents)
}

func parseVertexCredential(contents []byte) (vertexCredential, error) {
	var document vertexCredentialFile
	if err := json.Unmarshal(contents, &document); err != nil {
		return vertexCredential{}, errors.New("Vertex credential material is not valid JSON")
	}
	if document.Type != "service_account" || !googleProjectPattern.MatchString(document.ProjectID) ||
		!strings.Contains(document.ClientEmail, "@") || len(document.ClientEmail) > 320 ||
		document.PrivateKeyID == "" || len(document.PrivateKeyID) > 256 || document.TokenURI != googleTokenURI {
		return vertexCredential{}, errors.New("Vertex credential material has invalid service-account metadata")
	}
	block, _ := pem.Decode([]byte(document.PrivateKey))
	if block == nil || block.Type != "PRIVATE KEY" {
		return vertexCredential{}, errors.New("Vertex credential material has an invalid private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	clear(block.Bytes)
	if err != nil {
		return vertexCredential{}, errors.New("Vertex credential material has an invalid private key")
	}
	privateKey, ok := parsed.(*rsa.PrivateKey)
	if !ok || privateKey.N.BitLen() < 2048 {
		return vertexCredential{}, errors.New("Vertex credential material private key must be RSA-2048 or stronger")
	}
	return vertexCredential{
		ProjectID: document.ProjectID, ClientEmail: document.ClientEmail,
		PrivateKeyID: document.PrivateKeyID, PrivateKey: privateKey,
	}, nil
}

func readProtectedFile(path string, maximum int64) ([]byte, error) {
	pathInfo, err := os.Lstat(path)
	if err != nil {
		return nil, errors.New("inspect provider credential reference")
	}
	if pathInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("provider credential reference must not be a symbolic link")
	}
	if !pathInfo.Mode().IsRegular() || pathInfo.Size() < 2 || pathInfo.Size() > maximum || pathInfo.Mode().Perm()&0007 != 0 {
		return nil, errors.New("provider credential reference must be a bounded non-world-accessible regular file")
	}
	file, info, err := openProviderRegularReference(path, pathInfo)
	if err != nil {
		if errors.Is(err, errProviderReferenceNotRegular) {
			return nil, errors.New("provider credential reference must be a bounded non-world-accessible regular file")
		}
		if errors.Is(err, errProviderReferenceChanged) {
			return nil, errors.New("provider credential reference changed while opening")
		}
		return nil, errors.New("open provider credential reference")
	}
	defer file.Close()
	if !info.Mode().IsRegular() || info.Size() < 2 || info.Size() > maximum || info.Mode().Perm()&0007 != 0 {
		return nil, errors.New("provider credential reference must be a bounded non-world-accessible regular file")
	}
	contents, err := readBoundedProviderContents(file, maximum)
	if err != nil {
		if errors.Is(err, errProviderReferenceOversized) {
			return nil, errors.New("provider credential reference exceeds its size limit")
		}
		return nil, errors.New("read provider credential reference")
	}
	return contents, nil
}

func (adapter *vertexAdapter) probe(ctx context.Context, provider ProviderConfig,
	space SpaceConfig,
) (int, error) {
	vector, err := adapter.embedText(ctx, provider, space, "Carlina Gallery provider health check")
	if err != nil {
		return 0, err
	}
	return len(vector), nil
}

func (adapter *vertexAdapter) embedImage(ctx context.Context, provider ProviderConfig,
	space SpaceConfig, mediaType string, data []byte,
) ([]float32, error) {
	var request vertexEmbeddingRequest
	request.EmbedContentConfig.OutputDimensionality = space.Dimension
	request.Content.Role = "user"
	request.Content.Parts = []vertexInputPart{{InlineData: &vertexInlineData{
		MediaType: mediaType, Data: base64.StdEncoding.EncodeToString(data),
	}}}
	return adapter.embed(ctx, provider, space, request)
}

func (adapter *vertexAdapter) embedText(ctx context.Context, provider ProviderConfig,
	space SpaceConfig, text string,
) ([]float32, error) {
	var request vertexEmbeddingRequest
	request.EmbedContentConfig.OutputDimensionality = space.Dimension
	request.Content.Role = "user"
	request.Content.Parts = []vertexInputPart{{Text: text}}
	return adapter.embed(ctx, provider, space, request)
}

func (adapter *vertexAdapter) embed(ctx context.Context, _ ProviderConfig,
	space SpaceConfig, request vertexEmbeddingRequest,
) ([]float32, error) {
	token, err := adapter.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	endpoint := "https://aiplatform.googleapis.com/v1/projects/" +
		url.PathEscape(adapter.credential.ProjectID) + "/locations/global/publishers/google/models/" +
		url.PathEscape(space.ModelID) + ":embedContent"
	var response vertexEmbeddingResponse
	if err := providerJSONRequest(ctx, adapter.client, http.MethodPost, endpoint,
		token, request, &response); err != nil {
		return nil, err
	}
	if response.Truncated {
		return nil, &ProviderError{Code: "provider.response_invalid", Retryable: false,
			Err: ErrProviderResponse}
	}
	if len(response.Embedding.Values) == 0 {
		return nil, &ProviderError{Code: "provider.response_invalid", Retryable: false,
			Err: ErrProviderResponse}
	}
	return response.Embedding.Values, nil
}

func (adapter *vertexAdapter) accessToken(ctx context.Context) (string, error) {
	adapter.mutex.Lock()
	defer adapter.mutex.Unlock()
	now := adapter.now().UTC()
	if adapter.token != "" && now.Add(2*time.Minute).Before(adapter.tokenUntil) {
		return adapter.token, nil
	}
	assertion, err := adapter.signedAssertion(now)
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, googleTokenURI,
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", &ProviderError{Code: "provider.authentication", Retryable: false,
			Err: ErrProviderUnavailable}
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "carlina-gallery-embedding/1")
	response, err := adapter.client.Do(request)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", &ProviderError{Code: "provider.timeout", Retryable: true, Err: err}
		}
		return "", &ProviderError{Code: "provider.authentication", Retryable: true,
			Err: ErrProviderUnavailable}
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
		return "", &ProviderError{Code: "provider.authentication", Retryable: response.StatusCode >= 500,
			Err: ErrProviderUnavailable}
	}
	var tokenResponse struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		TokenType   string `json:"token_type"`
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 64<<10))
	if err := decoder.Decode(&tokenResponse); err != nil || tokenResponse.AccessToken == "" ||
		tokenResponse.ExpiresIn < 60 || !strings.EqualFold(tokenResponse.TokenType, "Bearer") {
		return "", &ProviderError{Code: "provider.authentication", Retryable: false,
			Err: ErrProviderResponse}
	}
	adapter.token = tokenResponse.AccessToken
	adapter.tokenUntil = now.Add(time.Duration(tokenResponse.ExpiresIn) * time.Second)
	return adapter.token, nil
}

func (adapter *vertexAdapter) signedAssertion(now time.Time) (string, error) {
	header, _ := json.Marshal(map[string]string{
		"alg": "RS256", "typ": "JWT", "kid": adapter.credential.PrivateKeyID,
	})
	claims, _ := json.Marshal(map[string]any{
		"iss": adapter.credential.ClientEmail, "scope": googleCloudScope,
		"aud": googleTokenURI, "iat": now.Add(-30 * time.Second).Unix(),
		"exp": now.Add(time.Hour).Unix(),
	})
	encoded := base64.RawURLEncoding.EncodeToString(header) + "." +
		base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(encoded))
	signature, err := rsa.SignPKCS1v15(rand.Reader, adapter.credential.PrivateKey,
		crypto.SHA256, digest[:])
	clear(header)
	clear(claims)
	if err != nil {
		return "", &ProviderError{Code: "provider.authentication", Retryable: false,
			Err: ErrProviderUnavailable}
	}
	return encoded + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

var _ adapter = (*vertexAdapter)(nil)
