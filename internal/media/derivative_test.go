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

func TestDerivativeSourceNeedsAllItsFacts(t *testing.T) {
	valid := DerivativeSource{
		Reader: strings.NewReader("source"), Bytes: 6, SHA256: strings.Repeat("a", 64),
		Width: 120, Height: 80, Format: imageformat.FormatJPEG,
	}
	if err := validateDerivativeSource(valid, 6); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*DerivativeSource){
		"no reader":      func(source *DerivativeSource) { source.Reader = nil },
		"empty":          func(source *DerivativeSource) { source.Bytes = 0 },
		"too large":      func(source *DerivativeSource) { source.Bytes = 7 },
		"digest":         func(source *DerivativeSource) { source.SHA256 = "wrong" },
		"no width":       func(source *DerivativeSource) { source.Width = 0 },
		"unknown format": func(source *DerivativeSource) { source.Format = imageformat.FormatUnknown },
	} {
		t.Run(name, func(t *testing.T) {
			source := valid
			change(&source)
			if code, _, retryable := ClassifyDerivativeError(validateDerivativeSource(source, 6)); code != "media.source_facts" || retryable {
				t.Fatalf("code = %q, retryable = %t", code, retryable)
			}
		})
	}
}

func TestNewDerivativeTransformerKeepsTheConfiguredProfile(t *testing.T) {
	profilePath := filepath.Join(t.TempDir(), "srgb.icc")
	if err := os.WriteFile(profilePath, testICCProfile(), 0o600); err != nil {
		t.Fatal(err)
	}
	transformer, err := newVIPSDerivativeTransformer(DerivativeOptions{ICCProfile: profilePath}, fixedCommandRunner{})
	if err != nil || string(transformer.profile) != string(testICCProfile()) {
		t.Fatalf("newVIPSDerivativeTransformer() = %+v, %v", transformer, err)
	}
}

func TestClassifyDerivativeErrorIsBounded(t *testing.T) {
	code, message, retryable := ClassifyDerivativeError(derivativeFailure("media.source_facts", "a message", false))
	if code != "media.source_facts" || message != "a message" || retryable {
		t.Fatalf("ClassifyDerivativeError() = %q, %q, %t", code, message, retryable)
	}
	code, message, retryable = ClassifyDerivativeError(errors.New("secret native error"))
	if code != "media.derivative_failed" || strings.Contains(message, "secret") || !retryable {
		t.Fatalf("ClassifyDerivativeError(unknown) = %q, %q, %t", code, message, retryable)
	}
}

type fixedCommandRunner struct{}

func (fixedCommandRunner) Run(context.Context, string, ...string) ([]byte, error) { return nil, nil }
