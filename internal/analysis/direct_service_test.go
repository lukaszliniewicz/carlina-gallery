package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
)

func TestDirectNormalization(t *testing.T) {
	input := DirectRunInput{LibraryID: "00000000-0000-4000-8000-000000000001", RequestKey: "request", AssetIDs: []string{"00000000-0000-4000-8000-000000000002"}, ProviderKey: "vertex", Picture: media.PreviewMedium, ApproveExternal: true, AllowManaged: true}
	got, run, _, err := normalizeDirect(input)
	if err != nil {
		t.Fatal(err)
	}
	if got.ModelID != "gemini-3.8-flash" || got.MediaResolution != "high" || got.MaxOutputTokens != 4096 || run.BatchSize != 1 || run.MaxInFlight != 1 || run.LeaseSeconds != 300 {
		t.Fatalf("unexpected defaults: %+v %+v", got, run)
	}
	input.AssetIDs = append(input.AssetIDs, input.AssetIDs[0])
	if _, _, _, err = normalizeDirect(input); err == nil {
		t.Fatal("duplicate assets accepted")
	}
	input.AssetIDs = input.AssetIDs[:1]
	input.ApproveExternal = false
	if _, _, _, err = normalizeDirect(input); err == nil {
		t.Fatal("missing approval accepted")
	}
}
func TestDirectOutcomeClosed(t *testing.T) {
	if got := directOutcome(&providers.ProviderError{Code: "provider.authentication"}); got != "provider_auth" {
		t.Fatal(got)
	}
	if got := directOutcome(&providers.ProviderError{Code: "untrusted arbitrary code"}); got != "provider_error" {
		t.Fatal(got)
	}
	for _, code := range []string{"provider.remote_error", "provider.rate_limited", "provider.timeout", "provider.request_rejected"} {
		if got := directOutcome(&providers.ProviderError{Code: code}); got != "provider_unavailable" {
			t.Fatalf("%s mapped to %s", code, got)
		}
	}
}

func TestDirectRejectsInvalidComponentEnvelope(t *testing.T) {
	requested := []Component{Caption, OCR}
	for _, raw := range []string{
		`{"caption":{"status":"ok","text":"private"},"caption":{"status":"ok","text":"other"}}`,
		`{"caption":{"status":"ok","text":"private"},"extra":{"status":"ok"}}`,
		`null`,
	} {
		components, valid := directComponents([]byte(raw), requested, true)
		if valid || len(components) != len(requested) {
			t.Fatalf("invalid envelope accepted: %s", raw)
		}
		for _, component := range requested {
			if string(components[component]) != `{"status":"failed"}` {
				t.Fatalf("invalid envelope leaked content for %s", component)
			}
		}
	}
}

func TestDirectVisionInstructionsFrozenNodesAndBound(t *testing.T) {
	manifest := Manifest{Instructions: "Owner instructions", Nodes: []Node{{ID: "node-1", Key: "scene.test", Label: "Test scene", Definition: "A visible synthetic scene", Ancestors: []string{"parent-1"}, Facet: "scene"}}}
	text, err := directVisionInstructions(manifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Owner instructions", "Allowed taxonomy nodes (IDs, labels, definitions)", "node-1", "scene.test", "Test scene", "A visible synthetic scene"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q", want)
		}
	}
	if strings.Contains(text, "source_filename") || strings.Contains(text, "coordinates") {
		t.Fatal("unexpected private field")
	}
	manifest.Instructions = strings.Repeat("x", 65536)
	if _, err = directVisionInstructions(manifest); !errors.Is(err, ErrLimit) {
		t.Fatalf("oversize = %v", err)
	}
}

func TestDirectProviderFailureLogRedactsUntrustedData(t *testing.T) {
	var logs bytes.Buffer
	service := &directService{logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	service.logProviderFailure(context.Background(), &providers.ProviderError{Code: "secret-code", HTTPStatus: 999, Err: errors.New("secret-response")})
	service.logProviderFailure(context.Background(), &providers.ProviderError{Code: "provider.redirect_refused", HTTPStatus: 307, Err: errors.New("secret-location")})
	if strings.Contains(logs.String(), "secret") {
		t.Fatal("provider log leaked untrusted error or code")
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d log lines", len(lines))
	}
	var unknown, known map[string]any
	if json.Unmarshal([]byte(lines[0]), &unknown) != nil || json.Unmarshal([]byte(lines[1]), &known) != nil {
		t.Fatal("invalid log JSON")
	}
	if unknown["provider_code"] != "provider_error" || unknown["http_status"] != float64(0) || known["provider_code"] != "provider.redirect_refused" || known["http_status"] != float64(307) {
		t.Fatalf("unsafe diagnostic projection")
	}
	if len(unknown) != 5 || len(known) != 5 {
		t.Fatalf("unexpected diagnostic attributes")
	}
	if directOutcome(&providers.ProviderError{Code: "provider.redirect_refused"}) != "provider_unavailable" {
		t.Fatal("redirect did not stop run")
	}
}

func TestDirectFailureLogDoesNotEmitUntrustedErrorText(t *testing.T) {
	var logs bytes.Buffer
	service := &directService{logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	service.logProviderFailure(context.Background(), &providers.ProviderError{Code: "provider.request_rejected", HTTPStatus: 400, Err: errors.New("private-credential private-project responseFormat")})
	output := logs.String()
	if strings.Contains(output, "private") || strings.Contains(output, "responseFormat") {
		t.Fatal("untrusted error text leaked")
	}
}
