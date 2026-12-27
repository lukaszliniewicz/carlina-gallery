package analysis

import (
	"strings"
	"testing"
)

func TestManifestOCRLanguageGuidanceMatchesValidator(t *testing.T) {
	schema := resultSchema([]Component{OCR}, nil)
	props := schema["properties"].(map[string]any)
	choices := props["ocr"].(map[string]any)["oneOf"].([]any)
	success := choices[0].(map[string]any)["properties"].(map[string]any)
	item := success["languages"].(map[string]any)["items"].(map[string]any)
	if item["maxLength"] != 32 || !strings.Contains(item["description"].(string), "BCP 47") || !strings.Contains(coreInstructions, "BCP 47") {
		t.Fatal("missing bounded language guidance")
	}
	for _, tag := range []string{"en", "en-GB", "zh-Hans"} {
		p := OCRPayload{Assessment: "readable", Text: "example", Languages: []string{tag}}
		if err := normalizeOCR(&p); err != nil {
			t.Fatalf("valid tag %q rejected", tag)
		}
	}
	p := OCRPayload{Assessment: "readable", Text: "example", Languages: []string{"English"}}
	if normalizeOCR(&p) == nil {
		t.Fatal("language name accepted")
	}
}
