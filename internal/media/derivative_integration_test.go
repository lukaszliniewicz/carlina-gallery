//go:build integration

package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testmedia"
)

func TestVIPSDerivativeTransformerRealCodecs(t *testing.T) {
	if os.Getenv("CARLINA_DERIVATIVE_TEST_ENABLED") != "1" {
		t.Skip("CARLINA_DERIVATIVE_TEST_ENABLED is not set")
	}
	vipsCommand := strings.TrimSpace(os.Getenv("CARLINA_DERIVATIVE_TEST_VIPS"))
	if vipsCommand == "" {
		vipsCommand = "vips"
	}
	vipsHeaderCommand := strings.TrimSpace(os.Getenv("CARLINA_DERIVATIVE_TEST_VIPSHEADER"))
	if vipsHeaderCommand == "" {
		vipsHeaderCommand = "vipsheader"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	transformer, err := NewVIPSDerivativeTransformer(DerivativeOptions{
		VIPSCommand: vipsCommand, VIPSHeaderCommand: vipsHeaderCommand,
		ICCProfile:         os.Getenv("CARLINA_DERIVATIVE_TEST_ICC_PROFILE"),
		MaximumSourceBytes: 1 << 20, MaximumOutputBytes: 16 << 20,
	})
	if err != nil {
		t.Fatalf("NewVIPSDerivativeTransformer() error = %v", err)
	}
	fixture, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatalf("testmedia.InspectionJPEG() error = %v", err)
	}
	digest := sha256.Sum256(fixture)
	effortJXL, effortAVIF := 7, 6
	formats := []DerivativeFormat{
		{Key: "jxl", MediaType: "image/jxl", Extension: "jxl", Quality: 88, Effort: &effortJXL},
		{Key: "avif", MediaType: "image/avif", Extension: "avif", Quality: 55, Effort: &effortAVIF},
		{Key: "jpeg", MediaType: "image/jpeg", Extension: "jpg", Quality: 88, Progressive: true},
	}
	for _, format := range formats {
		t.Run(format.Key, func(t *testing.T) {
			output, err := transformer.Transform(ctx, DerivativeRequest{
				Source: DerivativeSource{
					Reader: bytes.NewReader(fixture), Bytes: int64(len(fixture)),
					SHA256: hex.EncodeToString(digest[:]), Width: 16, Height: 24, Format: imageformat.FormatJPEG,
				},
				Recipe: DerivativeRecipe{Key: "micro", Width: 96, Height: 96, Fit: "cover"},
				Format: format, Focal: FocalPoint{X: 0.5, Y: 0.5},
			})
			if err != nil {
				t.Fatalf("Transform() error = %v", err)
			}
			temporary, ok := output.Reader.(*temporaryDerivativeReader)
			if !ok {
				t.Fatalf("output reader type = %T", output.Reader)
			}
			privateDirectory := temporary.directory
			encoded, readErr := io.ReadAll(output.Reader)
			closeErr := output.Reader.Close()
			if readErr != nil || closeErr != nil {
				t.Fatalf("read=%v close=%v", readErr, closeErr)
			}
			if _, err := os.Stat(privateDirectory); !os.IsNotExist(err) {
				t.Fatalf("private derivative directory remains after close: %v", err)
			}
			if output.Width != 16 || output.Height != 16 || output.MediaType != format.MediaType ||
				output.ProfileSHA256 == "" || output.Encoder != "libvips" || output.EncoderVersion == "" {
				t.Fatalf("output facts = %+v", output)
			}
			if !matchesDerivativeSignature(format.Key, encoded) {
				t.Fatalf("%s output has an invalid signature (%d bytes)", format.Key, len(encoded))
			}
			path := filepath.Join(t.TempDir(), "output."+format.Extension)
			if err := os.WriteFile(path, encoded, 0o600); err != nil {
				t.Fatalf("write encoded fixture: %v", err)
			}
			header, err := exec.CommandContext(ctx, vipsHeaderCommand, "-a", path).CombinedOutput()
			if err != nil {
				t.Fatalf("vipsheader output validation: %v", err)
			}
			metadata := strings.ToLower(string(header))
			if !strings.Contains(metadata, "icc-profile-data") || strings.Contains(metadata, "exif-ifd") || strings.Contains(metadata, "gps") {
				t.Fatalf("%s metadata was not reduced to the safe output set", format.Key)
			}
		})
	}

	contained, err := transformer.Transform(ctx, DerivativeRequest{
		Source: DerivativeSource{Reader: bytes.NewReader(fixture), Bytes: int64(len(fixture)),
			SHA256: hex.EncodeToString(digest[:]), Width: 16, Height: 24, Format: imageformat.FormatJPEG},
		Recipe: DerivativeRecipe{Key: "catalogue", Width: 768, Height: 768, Fit: "contain"},
		Format: formats[0], Focal: FocalPoint{X: 0.5, Y: 0.5},
	})
	if err != nil {
		t.Fatalf("Transform(contain) error = %v", err)
	}
	if contained.Width != 16 || contained.Height != 24 {
		t.Fatalf("contain no-upscale output = %dx%d, want 16x24", contained.Width, contained.Height)
	}
	if err := contained.Reader.Close(); err != nil {
		t.Fatalf("close contain output: %v", err)
	}
}

func matchesDerivativeSignature(format string, value []byte) bool {
	switch format {
	case "jpeg":
		return len(value) >= 2 && value[0] == 0xff && value[1] == 0xd8
	case "avif":
		return len(value) >= 12 && string(value[4:8]) == "ftyp"
	case "jxl":
		return len(value) >= 2 && ((value[0] == 0xff && value[1] == 0x0a) ||
			(len(value) >= 12 && string(value[4:8]) == "JXL "))
	default:
		return false
	}
}
