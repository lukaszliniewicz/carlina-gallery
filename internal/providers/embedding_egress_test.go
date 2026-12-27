package providers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

type embeddingEgressTransport func(*http.Request) (*http.Response, error)

func (transport embeddingEgressTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}
func egressResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestEmbeddingEgressImmediatelyBeforeHTTP(t *testing.T) {
	denied := errors.New("synthetic authority lost")
	sends, callbacks := 0, 0
	client := &http.Client{Transport: embeddingEgressTransport(func(*http.Request) (*http.Response, error) { sends++; return egressResponse(`{}`), nil })}
	ctx := WithEmbeddingEgressAuthorization(context.Background(), func(context.Context) error { callbacks++; return denied })
	var result map[string]any
	if err := providerJSONRequest(ctx, client, http.MethodPost, "https://provider.example.test/embedding", "", map[string]string{"image": "synthetic"}, &result); !errors.Is(err, denied) {
		t.Fatalf("authorization error lost: %v", err)
	}
	if sends != 0 || callbacks != 1 {
		t.Fatalf("denied sends=%d callbacks=%d", sends, callbacks)
	}
	if err := providerJSONRequest(context.Background(), client, http.MethodPost, "https://provider.example.test/probe", "", nil, &result); err != nil {
		t.Fatal(err)
	}
	if sends != 1 {
		t.Fatalf("unscoped probe sends=%d", sends)
	}
}

func TestVertexEmbeddingEgressAfterDelayedOAuthAndCachedToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for _, cached := range []bool{false, true} {
		name := "refresh"
		if cached {
			name = "cached"
		}
		t.Run(name, func(t *testing.T) {
			denied := errors.New("synthetic source changed during OAuth")
			oauthStarted, releaseOAuth := make(chan struct{}), make(chan struct{})
			imageSends, callbackCalls := 0, 0
			adapter := &vertexAdapter{credential: vertexCredential{ProjectID: "synthetic-project", ClientEmail: "synthetic@example.test", PrivateKeyID: "synthetic", PrivateKey: key}, now: time.Now}
			adapter.client = &http.Client{Transport: embeddingEgressTransport(func(request *http.Request) (*http.Response, error) {
				if request.URL.String() == googleTokenURI {
					close(oauthStarted)
					select {
					case <-releaseOAuth:
					case <-request.Context().Done():
						return nil, request.Context().Err()
					}
					return egressResponse(`{"access_token":"synthetic-token","expires_in":3600,"token_type":"Bearer"}`), nil
				}
				imageSends++
				return egressResponse(`{"embedding":{"values":[1]}}`), nil
			})}
			if cached {
				adapter.token = "synthetic-token"
				adapter.tokenUntil = time.Now().Add(time.Hour)
			}
			revoked := cached
			ctx := WithEmbeddingEgressAuthorization(context.Background(), func(context.Context) error {
				callbackCalls++
				if !revoked {
					t.Error("callback ran before delayed token acquisition completed")
				}
				return denied
			})
			done := make(chan error, 1)
			go func() {
				_, err := adapter.embedImage(ctx, ProviderConfig{Kind: search.ProviderVertex}, SpaceConfig{ModelID: "synthetic", Dimension: 128}, "image/jpeg", []byte("synthetic JPEG"))
				done <- err
			}()
			if !cached {
				select {
				case <-oauthStarted:
				case <-time.After(5 * time.Second):
					t.Fatal("OAuth did not start")
				}
				revoked = true
				close(releaseOAuth)
			}
			select {
			case err := <-done:
				if !errors.Is(err, denied) {
					t.Fatalf("final-send denial = %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("embedding did not finish")
			}
			if imageSends != 0 || callbackCalls != 1 {
				t.Fatalf("denied Vertex image sends=%d callbacks=%d", imageSends, callbackCalls)
			}
		})
	}
}

func TestEmbeddingDisclosureMetadataUsesValidatedTransport(t *testing.T) {
	for _, test := range []struct {
		kind     search.ProviderKind
		endpoint string
		requires bool
	}{
		{search.ProviderOpenCLIP, "http://127.0.0.1:9000", false},
		{search.ProviderOpenCLIP, "http://[::1]:9000", false},
		{search.ProviderOpenCLIP, "http://localhost:9000", false},
		{search.ProviderOpenCLIP, "http://openclip:8096", false},
		{search.ProviderOpenCLIP, "http://192.168.1.20:8096", false},
		{search.ProviderOpenCLIP, "https://127.0.0.1:9000", false},
		{search.ProviderOpenCLIP, "https://embedding.example.test", true},
		{search.ProviderVertex, "", true},
		{search.ProviderLlamaCPP, "http://127.0.0.1:9000", true},
		{search.ProviderOpenAIMultimodal, "http://127.0.0.1:9000", true},
	} {
		definition, _ := ProviderConfig{Key: "looks-local-cpu", Kind: test.kind, Endpoint: test.endpoint}.definitions()
		if definition.RequiresDisclosure != test.requires {
			t.Fatalf("%s %s metadata=%+v", test.kind, test.endpoint, definition)
		}
	}
}
