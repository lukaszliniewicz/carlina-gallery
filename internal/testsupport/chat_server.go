package testsupport

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ChatRequest is a question to a ChatServer.
type ChatRequest struct {
	Key     string
	Words   string
	Picture []byte // a JPEG file, or nothing
	Form    string // how the answer is to be kept in form, or nothing
	// Body has all fields.
	Body map[string]json.RawMessage
}

// Colour is the answer to a check of the gallery, which sends plain pictures. It is
// empty if this is another question.
func (request ChatRequest) Colour() string {
	if !strings.Contains(request.Words, `"colour"`) {
		return ""
	}
	if isRed(base64.StdEncoding.EncodeToString(request.Picture)) {
		return `{"colour": "red"}`
	}
	return `{"colour": "blue"}`
}

func isRed(encoded string) bool {
	contents, _ := base64.StdEncoding.DecodeString(encoded)
	picture, err := jpeg.Decode(bytes.NewReader(contents))
	if err != nil {
		return false
	}
	red, _, blue, _ := picture.At(10, 10).RGBA()
	return red > blue
}

// What a ChatServer can do instead of answering with a status.
const (
	// ChatSilence keeps the caller waiting until they go away.
	ChatSilence = -1
	// ChatHalf stops in the middle of the answer.
	ChatHalf = -2
)

// NewChatServer stands in for a service with the interface of OpenAI at the address that
// it returns, which has a path. It has one model, called "model". The function gives a
// status, and with 200 what the model says. It can be called several times at once.
func NewChatServer(t testing.TB, reply func(ChatRequest) (status int, says string)) (address string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		if request.URL.Path == "/v1/models" {
			_ = json.NewEncoder(writer).Encode(map[string]any{"data": []any{map[string]any{"id": "model"}}})
			return
		}
		asked := ChatRequest{Key: strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")}
		var fields struct {
			Model    string `json:"model"`
			Messages []struct {
				Content []struct {
					Text     string `json:"text"`
					ImageURL struct {
						URL string `json:"url"`
					} `json:"image_url"`
				} `json:"content"`
			} `json:"messages"`
			ResponseFormat struct {
				Type string `json:"type"`
			} `json:"response_format"`
		}
		var body bytes.Buffer
		if _, err := body.ReadFrom(request.Body); err != nil || request.URL.Path != "/v1/chat/completions" ||
			json.Unmarshal(body.Bytes(), &asked.Body) != nil || json.Unmarshal(body.Bytes(), &fields) != nil ||
			fields.Model != "model" || len(fields.Messages) != 1 {
			http.Error(writer, "something private from the server", http.StatusNotFound)
			return
		}
		asked.Form = fields.ResponseFormat.Type
		for _, part := range fields.Messages[0].Content {
			asked.Words += part.Text
			if _, picture, found := strings.Cut(part.ImageURL.URL, "data:image/jpeg;base64,"); found {
				asked.Picture, _ = base64.StdEncoding.DecodeString(picture)
			}
		}
		status, says := reply(asked)
		answer, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
			"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": says},
		}}})
		switch status {
		case http.StatusOK:
			_, _ = writer.Write(answer)
		case ChatSilence:
			<-request.Context().Done()
		case ChatHalf:
			writer.Header().Set("Content-Length", "10000")
			_, _ = writer.Write(answer[:len(answer)/2])
		default:
			http.Error(writer, "something private from the server", status)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL + "/v1"
}
