package providers

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func describingProvider(address string) ProviderConfig {
	return ProviderConfig{
		Key: "home", Kind: search.ProviderOpenAICompatible, DisplayName: "At home", Endpoint: address, RequestTimeout: "30m",
		Describes: &DescribingModel{ID: "model", AtOnce: 2, Extra: json.RawMessage(`{"chat_template_kwargs": {"enable_thinking": false}}`)},
	}
}

func TestADescribingModelIsAskedInTheWayThatWorks(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		reply func(testsupport.ChatRequest) (int, string)
		want  string // how it answers, or what is wrong
	}{
		"with a schema": {func(asked testsupport.ChatRequest) (int, string) { return http.StatusOK, asked.Colour() }, "json_schema"},
		"without a schema": {func(asked testsupport.ChatRequest) (int, string) {
			if asked.Form == "json_schema" {
				return http.StatusBadRequest, ""
			}
			return http.StatusOK, asked.Colour()
		}, "json_object"},
		"with a schema that it ignores": {func(asked testsupport.ChatRequest) (int, string) {
			if asked.Form == "json_schema" {
				return http.StatusOK, "It is a colour."
			}
			return http.StatusOK, asked.Colour()
		}, "json_object"},
		"with words around the answer": {func(asked testsupport.ChatRequest) (int, string) {
			if asked.Form != "" {
				return http.StatusInternalServerError, ""
			}
			return http.StatusOK, "<think>Is it {green}?</think>Here you are:\n```json\n" + asked.Colour() + "\n```"
		}, "text"},
		"without pictures": {func(asked testsupport.ChatRequest) (int, string) {
			if len(asked.Picture) != 0 {
				return http.StatusInternalServerError, ""
			}
			return http.StatusOK, "{}"
		}, "provider.capability_mismatch"},
		"with a guess":          {func(testsupport.ChatRequest) (int, string) { return http.StatusOK, `{"colour": "red"}` }, "provider.capability_mismatch"},
		"without any structure": {func(testsupport.ChatRequest) (int, string) { return http.StatusOK, "I see a colour." }, "provider.unusable_answers"},
		"only refusals":         {func(testsupport.ChatRequest) (int, string) { return http.StatusBadRequest, "" }, "provider.request_rejected"},
		"with another key":      {func(testsupport.ChatRequest) (int, string) { return http.StatusUnauthorized, "" }, "provider.authentication"},
		"later":                 {func(testsupport.ChatRequest) (int, string) { return http.StatusTooManyRequests, "" }, "provider.rate_limited"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			found, err := MeasureDescribing(t.Context(), describingProvider(testsupport.NewChatServer(t, test.reply)), []byte("secret"))
			got := ""
			if err != nil {
				got = ErrorCode(err)
				if strings.Contains(err.Error(), "private") {
					t.Errorf("the error repeats the answer: %v", err)
				}
			} else {
				got = found.Describes.Answers
			}
			if got != test.want {
				t.Fatalf("got %s (%v), want %s", got, err, test.want)
			}
		})
	}
}

func TestADescribingModelIsLookedForAtItsAddress(t *testing.T) {
	t.Parallel()
	address := testsupport.NewChatServer(t, func(asked testsupport.ChatRequest) (int, string) { return http.StatusOK, asked.Colour() })
	other := describingProvider(address)
	other.Describes.ID = "other"
	_, err := MeasureDescribing(t.Context(), other, nil)
	var failed *ProviderError
	if !errors.As(err, &failed) || failed.Code != "provider.model_unavailable" || len(failed.Models) != 1 || failed.Models[0] != "model" {
		t.Errorf("another model: %#v", err)
	}
	if _, err := MeasureDescribing(t.Context(), describingProvider(strings.TrimSuffix(address, "/v1")), nil); ErrorCode(err) != "provider.wrong_address" {
		t.Errorf("an address without its path: %v", err)
	}
}

// Some programs answer to any name, but list the model under their own. If it sees no
// pictures, that is what somebody has to know.
func TestAModelWithAnotherNameInTheListIsNotMissing(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		var body bytes.Buffer
		_, _ = body.ReadFrom(request.Body)
		switch {
		case request.URL.Path == "/v1/models":
			_, _ = writer.Write([]byte(`{"data": [{"id": "words-only.gguf"}]}`))
		case strings.Contains(body.String(), "image_url"):
			http.Error(writer, "this model sees no pictures", http.StatusInternalServerError)
		default:
			_, _ = writer.Write([]byte(`{"choices": [{"finish_reason": "stop", "message": {"content": "{}"}}]}`))
		}
	}))
	t.Cleanup(server.Close)
	if _, err := MeasureDescribing(t.Context(), describingProvider(server.URL+"/v1"), nil); ErrorCode(err) != "provider.capability_mismatch" {
		t.Errorf("a model without eyes under another name: %v", err)
	}
}

func TestADescribingModelGetsTheWholeQuestion(t *testing.T) {
	t.Parallel()
	var mutex sync.Mutex
	var asked testsupport.ChatRequest
	status, says := http.StatusOK, ""
	config := describingProvider(testsupport.NewChatServer(t, func(request testsupport.ChatRequest) (int, string) {
		mutex.Lock()
		defer mutex.Unlock()
		asked = request
		if says == "" {
			return status, request.Colour()
		}
		return status, says
	}))
	config, err := MeasureDescribing(t.Context(), config, []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	registry := NewRegistry()
	if err := registry.Add(config, []byte("secret")); err != nil {
		t.Fatal(err)
	}
	known := registry.VisionProviders()
	if len(known) != 1 || known[0].Models[0] != "model" || known[0].AtOnce != 2 || known[0].Timeout != 30*time.Minute {
		t.Fatalf("providers = %+v", known)
	}
	question := validVisionTestRequest(t)
	question.ModelID = "model"
	ask := func(answer string, withStatus int) (string, string) {
		mutex.Lock()
		status, says = withStatus, answer
		mutex.Unlock()
		response, err := registry.GenerateVision(t.Context(), "home", known[0].ConfigDigest, question)
		if err != nil {
			return "", ErrorCode(err)
		}
		return string(response.Components), ""
	}
	if answer, problem := ask(`{"caption": "A garden"}`, http.StatusOK); answer != `{"caption": "A garden"}` || problem != "" {
		t.Errorf("answer = %s, %s", answer, problem)
	}
	if asked.Key != "secret" || string(asked.Picture) != string(question.Image) || !strings.Contains(asked.Words, question.Instructions) ||
		!strings.Contains(asked.Words, string(question.ResponseSchema)) || asked.Form != "json_schema" ||
		string(asked.Body["max_tokens"]) != "8192" || string(asked.Body["chat_template_kwargs"]) != `{"enable_thinking":false}` {
		t.Errorf("question = %s, form %s, fields %v", asked.Words, asked.Form, asked.Body["chat_template_kwargs"])
	}
	for name, test := range map[string]struct {
		status        int
		says, problem string
	}{
		"nonsense":       {http.StatusOK, "A garden.", "vision.response_invalid"},
		"half an answer": {testsupport.ChatHalf, "A garden.", "provider.response_invalid"},
		"an error":       {http.StatusInternalServerError, "x", "provider.remote_error"},
	} {
		if _, problem := ask(test.says, test.status); problem != test.problem {
			t.Errorf("%s: %s, want %s", name, problem, test.problem)
		}
	}
	question.ModelID = "gemini-3.8-flash"
	if _, problem := ask("{}", http.StatusOK); problem != "vision.request_invalid" {
		t.Errorf("another model: %s", problem)
	}
}

func TestADescribingProviderHasLimits(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*ProviderConfig){
		"no model":               func(config *ProviderConfig) { config.Describes = nil },
		"a model without a name": func(config *ProviderConfig) { config.Describes.ID = " " },
		"nothing at once":        func(config *ProviderConfig) { config.Describes.AtOnce = 0 },
		"too many at once":       func(config *ProviderConfig) { config.Describes.AtOnce = 17 },
		"a very short answer":    func(config *ProviderConfig) { config.Describes.AnswerTokens = 255 },
		"an endless answer":      func(config *ProviderConfig) { config.Describes.AnswerTokens = 65_537 },
		"extra fields as a list": func(config *ProviderConfig) { config.Describes.Extra = json.RawMessage(`[1]`) },
		"extra fields of ours":   func(config *ProviderConfig) { config.Describes.Extra = json.RawMessage(`{"model": "other"}`) },
		"too many extra fields": func(config *ProviderConfig) {
			config.Describes.Extra = json.RawMessage(`{"x": "` + strings.Repeat("x", 4096) + `"}`)
		},
		"more than an hour":        func(config *ProviderConfig) { config.RequestTimeout = "61m" },
		"an address with a query":  func(config *ProviderConfig) { config.Endpoint += "?key=1" },
		"a key in the address":     func(config *ProviderConfig) { config.Endpoint = "https://me:secret@models.example.com/v1" },
		"another kind of provider": func(config *ProviderConfig) { config.Kind = search.ProviderLlamaCPP },
	} {
		config := describingProvider("https://models.example.com/v1/")
		config.Describes.Answers = answersBySchema
		if normal, err := config.Normalize(); err != nil || normal.Endpoint != "https://models.example.com/v1" {
			t.Fatalf("before the change: %+v, %v", normal, err)
		}
		change(&config)
		if _, err := config.Normalize(); err == nil {
			t.Errorf("%s is accepted", name)
		}
	}
}
