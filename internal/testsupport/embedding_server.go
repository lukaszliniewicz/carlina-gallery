package testsupport

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// EmbeddingServer answers like an OpenAI-compatible server with one model for
// texts and pictures. The same input always gets the same vector.
type EmbeddingServer struct {
	URL string

	mutex    sync.Mutex
	model    EmbeddingModel
	requests int
}

// EmbeddingModel is what an EmbeddingServer holds at the moment.
type EmbeddingModel struct {
	Name    string
	Key     string // no key is asked for when it is empty
	Weights string // other weights give other vectors
	Blind   bool   // every picture gets the same vector
	Status  int    // answered instead of a vector, if not zero
}

func NewEmbeddingServer(t testing.TB, model EmbeddingModel) *EmbeddingServer {
	t.Helper()
	server := &EmbeddingServer{model: model}
	listener := httptest.NewServer(http.HandlerFunc(server.serve))
	t.Cleanup(listener.Close)
	server.URL = listener.URL
	return server
}

// Load replaces the model.
func (server *EmbeddingServer) Load(model EmbeddingModel) {
	server.mutex.Lock()
	defer server.mutex.Unlock()
	server.model = model
}

// Requests counts everything that has reached the server.
func (server *EmbeddingServer) Requests() int {
	server.mutex.Lock()
	defer server.mutex.Unlock()
	return server.requests
}

func (server *EmbeddingServer) serve(writer http.ResponseWriter, request *http.Request) {
	server.mutex.Lock()
	model := server.model
	server.requests++
	server.mutex.Unlock()
	if model.Key != "" && request.Header.Get("Authorization") != "Bearer "+model.Key {
		http.Error(writer, "the key is wrong", http.StatusUnauthorized)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	if request.URL.Path == "/v1/models" {
		_ = json.NewEncoder(writer).Encode(map[string]any{"data": []any{map[string]any{"id": model.Name}}})
		return
	}
	var body struct {
		Input []struct {
			Content []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ImageURL struct {
					URL string `json:"url"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"input"`
	}
	if request.URL.Path != "/v1/embeddings" || json.NewDecoder(request.Body).Decode(&body) != nil ||
		len(body.Input) != 1 || len(body.Input[0].Content) != 1 {
		http.Error(writer, "unexpected request", http.StatusBadRequest)
		return
	}
	if model.Status != 0 {
		http.Error(writer, "something private from the server", model.Status)
		return
	}
	content := body.Input[0].Content[0]
	if model.Blind {
		content.ImageURL.URL = ""
	}
	hash := sha256.Sum256([]byte(model.Weights + "\x00" + content.Type + "\x00" + content.Text + "\x00" + content.ImageURL.URL))
	vector := make([]float32, 128)
	for index := range vector {
		vector[index] = float32(hash[index%len(hash)]) + float32(index)
	}
	_ = json.NewEncoder(writer).Encode(map[string]any{
		"model": model.Name, "data": []any{map[string]any{"index": 0, "embedding": vector}},
	})
}
