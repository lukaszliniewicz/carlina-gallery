package testsupport

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// JudgeRequest is a question to a model for a second look.
type JudgeRequest struct {
	Key     string
	Words   string
	Picture string // as a data address
}

// Judged is the answer to a check of the gallery, which sends plain pictures. It is negative
// if this is another question.
func (request JudgeRequest) Judged() float64 {
	if request.Words != "a plain red picture" {
		return -1
	}
	_, encoded, _ := strings.Cut(request.Picture, ",")
	return map[bool]float64{true: 0.9, false: 0.1}[isRed(encoded)]
}

// NewJudgeServer stands in for a service with a model for a second look, called "model". The
// function gives a status, and with 200 how likely the picture fits the words. It can be
// called several times at once.
func NewJudgeServer(t testing.TB, reply func(JudgeRequest) (status int, likely float64)) (address string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/models" {
			_, _ = writer.Write([]byte(`{"data":[{"id":"model"}]}`))
			return
		}
		var body struct {
			Model string `json:"model"`
			State struct {
				Search string `json:"search"`
			} `json:"state"`
			Images []string `json:"images"`
		}
		if request.URL.Path != "/v1/systemone" || json.NewDecoder(request.Body).Decode(&body) != nil || body.Model != "model" || len(body.Images) != 1 {
			http.Error(writer, "something private from the server", http.StatusNotFound)
			return
		}
		status, likely := reply(JudgeRequest{
			Key: strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer "), Words: body.State.Search, Picture: body.Images[0],
		})
		if status != http.StatusOK {
			http.Error(writer, "something private from the server", status)
			return
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{"answers": map[string]any{"match": map[string]any{"noul": likely}}})
	}))
	t.Cleanup(server.Close)
	return server.URL + "/v1"
}
