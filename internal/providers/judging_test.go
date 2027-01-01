package providers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image/jpeg"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// judgingServer has one model, "model", that knows a red picture. It understands the ways
// that are true.
type judgingServer struct {
	decides, says, thinks bool
	// blind is a model that gives the same answer for every picture.
	blind bool
	asked atomic.Int32
	keys  atomic.Value
}

func (server *judgingServer) start(t *testing.T) string {
	t.Helper()
	started := httptest.NewServer(http.HandlerFunc(server.answer))
	t.Cleanup(started.Close)
	return started.URL
}

func (server *judgingServer) answer(writer http.ResponseWriter, request *http.Request) {
	server.keys.Store(request.Header.Get("Authorization"))
	var body struct {
		Model     string   `json:"model"`
		Images    []string `json:"images"`
		Questions map[string]struct {
			Type string `json:"type"`
		} `json:"questions"`
		Messages []struct {
			Content []struct {
				ImageURL struct {
					URL string `json:"url"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"messages"`
		Options struct {
			Thinks *bool `json:"enable_thinking"`
		} `json:"chat_template_kwargs"`
	}
	if request.URL.Path == "/v1/models" {
		_, _ = writer.Write([]byte(`{"data":[{"id":"model"}]}`))
		return
	}
	if json.NewDecoder(request.Body).Decode(&body) != nil || body.Model != "model" {
		http.Error(writer, "something private", http.StatusNotFound)
		return
	}
	server.asked.Add(1)
	switch {
	case request.URL.Path == "/v1/systemone" && server.decides && body.Questions["match"].Type == "noul":
		_ = json.NewEncoder(writer).Encode(map[string]any{"answers": map[string]any{"match": map[string]any{"noul": server.likely(body.Images[0])}}})
	case request.URL.Path == "/v1/chat/completions" && server.says:
		first := "<think>"
		if !server.thinks || body.Options.Thinks != nil && !*body.Options.Thinks {
			first = "yes"
		}
		likely := server.likely(body.Messages[0].Content[0].ImageURL.URL)
		_ = json.NewEncoder(writer).Encode(map[string]any{"choices": []any{map[string]any{"logprobs": map[string]any{"content": []any{
			map[string]any{"top_logprobs": []any{
				map[string]any{"token": first, "logprob": math.Log(likely * 0.9)},
				map[string]any{"token": map[bool]string{true: " No", false: "Well"}[first == "yes"], "logprob": math.Log((1 - likely) * 0.9)},
			}},
		}}}}})
	default:
		http.Error(writer, "something private", http.StatusNotFound)
	}
}

func (server *judgingServer) likely(address string) float64 {
	if server.blind {
		return 0.5
	}
	contents, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(address, "data:image/jpeg;base64,"))
	picture, err := jpeg.Decode(strings.NewReader(string(contents)))
	if err != nil {
		return 0.5
	}
	if red, _, blue, _ := picture.At(10, 10).RGBA(); red > blue {
		return 0.75
	}
	return 0.25
}

func judging(address string) ProviderConfig {
	return ProviderConfig{
		Key: "again", Kind: "second_look", DisplayName: "Again", Endpoint: address,
		RequestTimeout: "10s", Judges: &JudgingModel{ID: "model", AtOnce: 2},
	}
}

func TestAModelForASecondLookIsAskedInTheWayThatWorks(t *testing.T) {
	for name, test := range map[string]struct {
		server *judgingServer
		way    string
		code   string
	}{
		"it decides":                       {&judgingServer{decides: true, says: true}, asksForDecision, ""},
		"it says a word":                   {&judgingServer{says: true}, asksForWord, ""},
		"it would think first":             {&judgingServer{says: true, thinks: true}, asksForWordAtOnce, ""},
		"it does not see the picture":      {&judgingServer{says: true, blind: true}, "", "provider.capability_mismatch"},
		"it does none of this":             {&judgingServer{}, "", "provider.capability_mismatch"},
		"it decides without seeing it":     {&judgingServer{decides: true, blind: true}, "", "provider.capability_mismatch"},
		"it decides blindly but says well": {&judgingServer{decides: true, says: true, blind: true}, "", "provider.capability_mismatch"},
	} {
		t.Run(name, func(t *testing.T) {
			config, err := MeasureJudging(t.Context(), judging(test.server.start(t)), []byte("a key"))
			if test.code != "" {
				if ErrorCode(err) != test.code {
					t.Fatalf("error = %v, want %s", err, test.code)
				}
				return
			}
			if err != nil || config.Judges.Asks != test.way {
				t.Fatalf("config = %+v, %v, want to ask with %s", config.Judges, err, test.way)
			}
			if key := test.server.keys.Load(); key != "Bearer a key" {
				t.Errorf("the key was %q", key)
			}
			registry := NewRegistry()
			if err := registry.Add(config, []byte("a key")); err != nil {
				t.Fatal(err)
			}
			judge := registry.Judges()[0]
			picture, err := colourfulPicture(1, 300, 200)
			if err != nil {
				t.Fatal(err)
			}
			if likely, err := registry.Judge(t.Context(), judge.Key, judge.ConfigDigest, "words", picture, nil); err != nil || math.Abs(likely-0.25) > 1e-6 && math.Abs(likely-0.75) > 1e-6 {
				t.Errorf("likely = %v, %v", likely, err)
			}
			before, refused := test.server.asked.Load(), errors.New("refused")
			if _, err := registry.Judge(t.Context(), judge.Key, judge.ConfigDigest, "words", picture, func(context.Context) error { return refused }); !errors.Is(err, refused) {
				t.Errorf("error = %v, want that of the permission", err)
			}
			if _, err := registry.Judge(t.Context(), judge.Key, "another", "words", picture, nil); !errors.Is(err, ErrProviderConfigMismatch) {
				t.Errorf("error = %v after a change", err)
			}
			if test.server.asked.Load() != before {
				t.Error("a picture left without permission")
			}
		})
	}
}

func TestAModelForASecondLookIsLookedForByItsName(t *testing.T) {
	server := judgingServer{decides: true, says: true}
	config := judging(server.start(t))
	config.Judges.ID = "other"
	_, err := MeasureJudging(t.Context(), config, nil)
	var failed *ProviderError
	if !errors.As(err, &failed) || failed.Code != "provider.model_unavailable" || len(failed.Models) != 1 || failed.Models[0] != "model" {
		t.Fatalf("error = %#v", err)
	}
	if strings.Contains(err.Error(), "private") {
		t.Errorf("the error has words of the server: %v", err)
	}
}

func TestTheSpeedIsThatOfSeveralPictures(t *testing.T) {
	var asked atomic.Int32
	speed, err := measureSpeed(t.Context(), 2, 300*time.Millisecond, func(_ context.Context, number int) error {
		asked.Add(1)
		if number == 0 {
			time.Sleep(700 * time.Millisecond) // The model is being loaded.
		}
		time.Sleep(20 * time.Millisecond)
		return nil
	})
	if err != nil || speed.PerSecond < 40 || speed.PerSecond > 101 || speed.LoadingSeconds < 0.5 || speed.LoadingSeconds > 1.2 || speed.MeasuredAt.IsZero() {
		t.Fatalf("speed = %+v, %v, after %d pictures", speed, err, asked.Load())
	}

	// A slow model gets one picture for each place and no more.
	asked.Store(0)
	speed, err = measureSpeed(t.Context(), 2, time.Millisecond, func(context.Context, int) error {
		asked.Add(1)
		time.Sleep(50 * time.Millisecond)
		return nil
	})
	if err != nil || asked.Load() != 3 || speed.PerSecond > 41 || speed.LoadingSeconds != 0 {
		t.Fatalf("speed = %+v, %v, after %d pictures", speed, err, asked.Load())
	}

	// A server that refuses a picture now and then still has a speed, and so has one that
	// takes no more after some.
	broken := errors.New("broken")
	for name, works := range map[string]func(number int) bool{
		"now and then": func(number int) bool { return number%3 != 2 },
		"at first":     func(number int) bool { return number < 10 },
	} {
		if speed, err := measureSpeed(t.Context(), 2, 100*time.Millisecond, func(_ context.Context, number int) error {
			time.Sleep(5 * time.Millisecond)
			if works(number) {
				return nil
			}
			return broken
		}); err != nil || speed.PerSecond < 20 || speed.PerSecond > 401 {
			t.Errorf("%s: speed = %+v, %v", name, speed, err)
		}
	}
	if _, err := measureSpeed(t.Context(), 2, time.Second, func(_ context.Context, number int) error {
		if number == 0 {
			return nil
		}
		return broken
	}); !errors.Is(err, broken) {
		t.Errorf("error = %v", err)
	}
}

func TestTheSpeedOfAModelForASecondLook(t *testing.T) {
	server := judgingServer{says: true}
	config, err := MeasureJudging(t.Context(), judging(server.start(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	server.asked.Store(0)
	speed, err := MeasureSpeed(t.Context(), config, nil)
	if err != nil || speed.PerSecond <= 0 || server.asked.Load() != speedPictures+1 {
		t.Fatalf("speed = %+v, %v, after %d pictures", speed, err, server.asked.Load())
	}
}
