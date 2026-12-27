//go:build integration

package media

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

func TestVIPSCropRenderBounds(t *testing.T) {
	ctx, cancel, runner, transformer, scratch := qualificationEnvironment(t)
	defer cancel()
	ctx, cancelBounds := context.WithTimeout(ctx, 45*time.Second)
	defer cancelBounds()
	if !VIPSHeaderHealthyIsolated(ctx, runner.header) {
		t.Fatal("private native runtime did not pass the current header and crop/render handshake")
	}

	fixtureRoot := t.TempDir()
	encoded := qualificationPatternJPEG(t, 640, 480, false)
	fixture := qualificationWriteFixture(t, fixtureRoot, "crop-render-bounds", encoded, 640, 480, false, false)
	targets := qualificationTargets("three")
	source := DerivativeSource{Reader: bytes.NewReader(encoded), Bytes: int64(len(encoded)), SHA256: fixture.SHA256,
		Width: fixture.Width, Height: fixture.Height, Format: imageformat.FormatJPEG}
	batch, err := transformer.BeginBatch(ctx, source, targets)
	if err != nil {
		t.Fatalf("prepare generated oriented source: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = batch.Close()
		}
	})
	nativeBatch, ok := batch.(*vipsDerivativeBatch)
	if !ok || nativeBatch.direct || nativeBatch.orientedPath == "" {
		t.Fatal("three-target qualification plan did not prepare a shared oriented source")
	}

	target := targets[1]
	left, top, cropWidth, cropHeight := focalCrop(source.Width, source.Height,
		target.Recipe.Width, target.Recipe.Height, target.Focal.X, target.Focal.Y)
	outputRoot := t.TempDir()
	baseArgs := func(outputPath string) []string {
		threads := transformer.options.VIPSConcurrency
		if threads <= 0 {
			threads = 1
		}
		allowUpscale, progressive := "0", "0"
		if target.Recipe.AllowUpscale {
			allowUpscale = "1"
		}
		if target.Format.Progressive {
			progressive = "1"
		}
		return []string{
			"--jpeg-crop-render-json-v1", strconv.Itoa(threads), strconv.FormatInt(int64(1<<40), 10),
			strconv.Itoa(source.Width), strconv.Itoa(source.Height), strconv.Itoa(left), strconv.Itoa(top),
			strconv.Itoa(cropWidth), strconv.Itoa(cropHeight), strconv.Itoa(target.Recipe.Width), strconv.Itoa(target.Recipe.Height),
			allowUpscale, strconv.Itoa(target.Format.Quality), progressive,
			strconv.FormatInt(transformer.options.MaximumOutputBytes, 10), nativeBatch.orientedPath, outputPath, nativeBatch.profilePath,
		}
	}
	run := func(arguments []string) ([]byte, error) {
		return runner.Run(ctx, runner.header, arguments...)
	}
	rejectedWithoutOutput := func(t *testing.T, name string, arguments []string) {
		t.Helper()
		outputPath := arguments[16]
		stdout, runErr := run(arguments)
		if runErr == nil || len(stdout) != 0 {
			t.Fatalf("%s was not rejected without stdout", name)
		}
		if _, statErr := os.Lstat(outputPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s left an output file", name)
		}
	}

	validOutput := filepath.Join(outputRoot, "valid.jpg")
	validJSON, err := run(baseArgs(validOutput))
	if err != nil {
		t.Fatalf("bounded JPEG crop render failed: %v", err)
	}
	facts, err := parseImageFacts(validJSON)
	if err != nil || facts.Width != target.Recipe.Width || facts.Height != target.Recipe.Height || !facts.ICCProfile {
		t.Fatalf("bounded JPEG crop render facts are invalid: facts=%+v err=%v", facts, err)
	}
	outputBytes := qualificationReadFile(t, validOutput)
	if len(outputBytes) == 0 || !matchesDerivativeSignature("jpeg", outputBytes) {
		t.Fatal("bounded JPEG crop render did not create a nonempty JPEG")
	}
	if err := os.Remove(validOutput); err != nil {
		t.Fatal("remove test-owned successful output")
	}

	t.Run("maximum-output-bytes", func(t *testing.T) {
		arguments := baseArgs(filepath.Join(outputRoot, "output-limit.jpg"))
		arguments[14] = "1"
		rejectedWithoutOutput(t, "output byte limit", arguments)
	})
	t.Run("out-of-range-crop", func(t *testing.T) {
		arguments := baseArgs(filepath.Join(outputRoot, "crop-bounds.jpg"))
		arguments[5] = strconv.Itoa(source.Width)
		rejectedWithoutOutput(t, "out-of-range crop", arguments)
	})
	t.Run("declared-source-width", func(t *testing.T) {
		arguments := baseArgs(filepath.Join(outputRoot, "source-width.jpg"))
		arguments[3] = strconv.Itoa(source.Width + 1)
		rejectedWithoutOutput(t, "declared source width mismatch", arguments)
	})
	t.Run("existing-output", func(t *testing.T) {
		outputPath := filepath.Join(outputRoot, "existing.jpg")
		sentinel := []byte("preserve this existing output")
		qualificationWriteExclusive(t, outputPath, sentinel)
		arguments := baseArgs(outputPath)
		stdout, runErr := run(arguments)
		if runErr == nil || len(stdout) != 0 {
			t.Fatal("existing output was not rejected without stdout")
		}
		contents, readErr := os.ReadFile(outputPath)
		if readErr != nil || !bytes.Equal(contents, sentinel) {
			t.Fatal("existing output contents changed")
		}
	})
	for _, invalid := range []struct {
		name  string
		index int
		value string
	}{
		{name: "threads-65", index: 1, value: "65"},
		{name: "negative-offset", index: 5, value: "-1"},
		{name: "target-16385", index: 9, value: "16385"},
		{name: "boolean-2", index: 11, value: "2"},
	} {
		t.Run("invalid-"+invalid.name, func(t *testing.T) {
			arguments := baseArgs(filepath.Join(outputRoot, invalid.name+".jpg"))
			arguments[invalid.index] = invalid.value
			rejectedWithoutOutput(t, invalid.name, arguments)
		})
	}
	t.Run("input-symlink", func(t *testing.T) {
		inputLink := filepath.Join(outputRoot, "input-link.v")
		if err := os.Symlink(nativeBatch.orientedPath, inputLink); err != nil {
			t.Fatalf("create test input symlink: %v", err)
		}
		arguments := baseArgs(filepath.Join(outputRoot, "input-symlink.jpg"))
		arguments[15] = inputLink
		rejectedWithoutOutput(t, "input symlink", arguments)
	})
	t.Run("profile-symlink", func(t *testing.T) {
		profileLink := filepath.Join(outputRoot, "profile-link.icc")
		if err := os.Symlink(nativeBatch.profilePath, profileLink); err != nil {
			t.Fatalf("create test profile symlink: %v", err)
		}
		arguments := baseArgs(filepath.Join(outputRoot, "profile-symlink.jpg"))
		arguments[17] = profileLink
		rejectedWithoutOutput(t, "profile symlink", arguments)
	})

	if err := batch.Close(); err != nil {
		t.Fatalf("close generated-source batch: %v", err)
	}
	closed = true
	qualificationAssertEmpty(t, scratch)
}
