package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

func TestCompactVisionSchemaPreservesCanonicalAuthority(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","additionalProperties":false,"required":["tags","const","oneOf"],"properties":{"tags":{"oneOf":[{"type":"object","properties":{"status":{"type":"string","const":"ok"},"node_id":{"type":"string","enum":["1","2","3","4","5","6","7","8","9"]},"confidence":{"type":["number","null"],"minimum":0,"maximum":1},"text":{"type":"string","maxLength":32},"items":{"type":"array","maxItems":8,"items":{"type":"string"}}}},{"type":"object","properties":{"status":{"type":"string","enum":["failed","not_assessed"]}}}]},"const":{"type":"string","description":"example"},"oneOf":{"type":"boolean"}}}`)
	original := append([]byte(nil), raw...)
	out, err := validatedVisionSchema(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, original) {
		t.Fatal("canonical input mutated")
	}
	var root map[string]any
	if err = json.Unmarshal(out, &root); err != nil {
		t.Fatal(err)
	}
	props := root["properties"].(map[string]any)
	if _, ok := props["const"]; !ok {
		t.Fatal("property const lost")
	}
	if _, ok := props["oneOf"]; !ok {
		t.Fatal("property oneOf lost")
	}
	tags := props["tags"].(map[string]any)
	if _, ok := tags["oneOf"]; ok {
		t.Fatal("oneOf retained")
	}
	branches := tags["anyOf"].([]any)
	first := branches[0].(map[string]any)["properties"].(map[string]any)
	if first["status"].(map[string]any)["enum"].([]any)[0] != "ok" {
		t.Fatal("const not projected")
	}
	if _, ok := first["node_id"].(map[string]any)["enum"]; ok {
		t.Fatal("large vocabulary retained")
	}
	confidence := first["confidence"].(map[string]any)
	if _, ok := confidence["minimum"]; ok {
		t.Fatal("minimum retained")
	}
	if _, ok := confidence["maximum"]; ok {
		t.Fatal("maximum retained")
	}
	if len(confidence["type"].([]any)) != 2 {
		t.Fatal("nullable union changed")
	}
	if _, ok := first["text"].(map[string]any)["maxLength"]; ok {
		t.Fatal("length retained")
	}
	if _, ok := first["items"].(map[string]any)["maxItems"]; ok {
		t.Fatal("item bound retained")
	}
	second := branches[1].(map[string]any)["properties"].(map[string]any)["status"].(map[string]any)
	if len(second["enum"].([]any)) != 2 {
		t.Fatal("small enum lost")
	}
	if root["additionalProperties"] != false || len(root["required"].([]any)) != 3 || props["const"].(map[string]any)["description"] != "example" {
		t.Fatal("structural authority lost")
	}
}
func TestVisionSchemaInvalidNeverReachesNetwork(t *testing.T) {
	deep := `{"type":"string"}`
	for range 66 {
		deep = `{"type":"array","items":` + deep + `}`
	}
	deep = `{"type":"object","properties":{"nested":` + deep + `}}`
	schemas := []string{`[]`, `null`, `{"type":"object","type":"object"}`, `{"type":"object","unknown":true}`, `{"type":"object","oneOf":[],"anyOf":[]}`, `{"type":"object","const":"ok","enum":["ok"]}`, `{"type":"object","properties":{"x":{"type":["string","number"]}}}`, `{"type":`, deep, `{"x":"` + strings.Repeat("x", maximumVisionFieldBytes) + `"}`}
	for _, raw := range schemas {
		t.Run(raw[:min(len(raw), 24)], func(t *testing.T) {
			transport := newVisionTestTransport(`{}`)
			registry, adapter := newVisionTestRegistry(search.ProviderVertex, transport)
			adapter.token = ""
			input := validVisionTestRequest(t)
			input.ResponseSchema = json.RawMessage(raw)
			_, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, input)
			assertVisionProviderErrorCode(t, err, "vision.request_invalid")
			if len(transport.requests) != 0 {
				t.Fatal("invalid schema made HTTP request")
			}
		})
	}
}

func TestVisionResolutionIsImagePartSpecific(t *testing.T) {
	for _, resolution := range []string{"low", "medium", "high"} {
		t.Run(resolution, func(t *testing.T) {
			transport := newVisionTestTransport(`{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"{}"}]}}]}`)
			registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
			input := validVisionTestRequest(t)
			input.MediaResolution = resolution
			if _, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, input); err != nil {
				t.Fatal(err)
			}
			var wire struct {
				Contents []struct {
					Parts []struct {
						MediaResolution *struct {
							Level string `json:"level"`
						} `json:"mediaResolution"`
					} `json:"parts"`
				} `json:"contents"`
			}
			if err := json.Unmarshal(transport.requests[0].Body, &wire); err != nil {
				t.Fatal(err)
			}
			parts := wire.Contents[0].Parts
			if parts[0].MediaResolution != nil || parts[1].MediaResolution == nil || parts[1].MediaResolution.Level != "MEDIA_RESOLUTION_"+strings.ToUpper(resolution) {
				t.Fatal("resolution is not pinned on image part")
			}
		})
	}
}
