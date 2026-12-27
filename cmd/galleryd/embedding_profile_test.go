package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
)

func TestPrepareEmbeddingProfileWritesExclusivePublicDefinition(t *testing.T) {
	t.Parallel()
	var mutex sync.Mutex
	images := map[string]int{}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mutex.Lock()
		defer mutex.Unlock()
		requests++
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/models" {
			_, _ = fmt.Fprint(w, `{"data":[{"id":"test-model"}]}`)
			return
		}
		var body struct {
			Input []struct {
				Content []struct {
					Type     string `json:"type"`
					ImageURL struct {
						URL string `json:"url"`
					} `json:"image_url"`
				} `json:"content"`
			} `json:"input"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Input) != 1 || len(body.Input[0].Content) != 1 {
			w.WriteHeader(400)
			return
		}
		vector := make([]float32, 128)
		part := body.Input[0].Content[0]
		if part.Type == "text" {
			vector[0] = 1
		} else {
			id, ok := images[part.ImageURL.URL]
			if !ok {
				id = len(images) + 1
				images[part.ImageURL.URL] = id
			}
			vector[id] = 1
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": vector}}})
	}))
	defer server.Close()
	dir := t.TempDir()
	input := filepath.Join(dir, "definition.json")
	output := filepath.Join(dir, "prepared.json")
	definition := `{"key":"test-profile","kind":"openai_multimodal","display_name":"Test profile","endpoint":` + fmt.Sprintf("%q", server.URL) + `,"spaces":[{"key":"test-space","version":1,"display_name":"Test space","model_id":"test-model","model_revision":"test-artifact-v1","dimension":128,"native_dimension":128,"adapter_contract":"carlina-openai-multimodal-v1","preprocessing":{"pooling":"mean"},"attestation_text":"placeholder","attestation_sha256":"` + strings.Repeat("0", 64) + `","attestation_image_sha256":"` + strings.Repeat("0", 64) + `"}]}`
	if err := os.WriteFile(input, []byte(definition), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	args := []string{"--definition-file", input, "--output-file", output}
	if err := runPrepareEmbeddingProfile(args, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	prepared, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := runtimeconfig.DecodeEmbeddingProfile(prepared)
	if err != nil || profile.Spaces[0].AttestationSHA256 == strings.Repeat("0", 64) || profile.Spaces[0].AttestationImageSHA256 == strings.Repeat("0", 64) {
		t.Fatalf("prepared definition invalid: %v", err)
	}
	info, err := os.Stat(output)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("output permissions are not private")
	}
	mutex.Lock()
	before := requests
	mutex.Unlock()
	if err := runPrepareEmbeddingProfile(args, &stdout, &stderr); err == nil {
		t.Fatal("existing output overwritten")
	}
	after, err := os.ReadFile(output)
	if err != nil || !bytes.Equal(prepared, after) {
		t.Fatal("existing output changed")
	}
	mutex.Lock()
	defer mutex.Unlock()
	if requests != before {
		t.Fatal("existing output triggered unnecessary inference")
	}
}

func TestEmbeddingProfileFileReaderRejectsPublicSecretAndSymlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "key")
	link := filepath.Join(dir, "link")
	if err := os.WriteFile(path, []byte("private-test-key"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readEmbeddingProfileFile(path, 4096, true); err == nil {
		t.Fatal("public secret file accepted")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readEmbeddingProfileFile(path, 4096, true); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, link); err != nil {
		t.Skip("symlink unavailable")
	}
	if _, err := readEmbeddingProfileFile(link, 4096, true); err == nil {
		t.Fatal("symlink accepted")
	}
}
