package media

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

func TestOriginalNeedsAllItsFacts(t *testing.T) {
	valid := Original{
		Reader: strings.NewReader("source"), Bytes: 6, SHA256: strings.Repeat("a", 64),
		Width: 120, Height: 80, Format: imageformat.FormatJPEG,
	}
	if err := validateOriginal(valid, 6); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Original){
		"no reader":      func(source *Original) { source.Reader = nil },
		"empty":          func(source *Original) { source.Bytes = 0 },
		"too large":      func(source *Original) { source.Bytes = 7 },
		"digest":         func(source *Original) { source.SHA256 = "wrong" },
		"no width":       func(source *Original) { source.Width = 0 },
		"unknown format": func(source *Original) { source.Format = imageformat.FormatUnknown },
	} {
		t.Run(name, func(t *testing.T) {
			source := valid
			change(&source)
			if code, _, retryable := ClassifyRenderError(validateOriginal(source, 6)); code != "media.source_facts" || retryable {
				t.Fatalf("code = %q, retryable = %t", code, retryable)
			}
		})
	}
}

func TestNewRendererKeepsTheConfiguredProfile(t *testing.T) {
	profilePath := filepath.Join(t.TempDir(), "srgb.icc")
	if err := os.WriteFile(profilePath, testICCProfile(), 0o600); err != nil {
		t.Fatal(err)
	}
	renderer, err := newRenderer(RendererOptions{ICCProfile: profilePath}, fixedCommandRunner{})
	if err != nil || string(renderer.profile) != string(testICCProfile()) {
		t.Fatalf("newRenderer() = %+v, %v", renderer, err)
	}
}

func TestClassifyRenderErrorIsBounded(t *testing.T) {
	code, message, retryable := ClassifyRenderError(renderFailure("media.source_facts", "a message", false))
	if code != "media.source_facts" || message != "a message" || retryable {
		t.Fatalf("ClassifyRenderError() = %q, %q, %t", code, message, retryable)
	}
	code, message, retryable = ClassifyRenderError(errors.New("secret native error"))
	if code != "media.preview_failed" || strings.Contains(message, "secret") || !retryable {
		t.Fatalf("ClassifyRenderError(unknown) = %q, %q, %t", code, message, retryable)
	}
}

type fixedCommandRunner struct{}

func (fixedCommandRunner) Run(context.Context, string, ...string) ([]byte, error) { return nil, nil }
