package media

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strconv"
)

const (
	imageFactsContract       = "libvips-image-facts-v1"
	jpegCropRenderContract   = "libvips-jpeg-crop-render-v1"
	imageFactsEncoderVersion = "vips-8.18.5"
	maximumImageFactsBytes   = 4096
	maximumImageFactsAxis    = 2147483647
)

type imageFacts struct {
	Contract       string
	EncoderVersion string
	Width          int
	Height         int
	Bands          int
	Pages          int
	ICCProfile     bool
}

// parseImageFacts accepts one small, closed native response. Tokenizing keys
// before decoding values also rejects duplicate keys, which struct decoding
// alone would silently accept.
func parseImageFacts(contents []byte) (imageFacts, error) {
	invalid := func() (imageFacts, error) {
		return imageFacts{}, derivativeFailure("media.tool_invalid", "media derivative tool reported invalid image facts", true)
	}
	if len(contents) == 0 || len(contents) > maximumImageFactsBytes {
		return invalid()
	}
	decoder := json.NewDecoder(bytes.NewReader(contents))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return invalid()
	}
	var facts imageFacts
	fields := map[string]any{
		"contract": &facts.Contract, "encoder_version": &facts.EncoderVersion,
		"width": &facts.Width, "height": &facts.Height, "bands": &facts.Bands,
		"pages": &facts.Pages, "icc_profile": &facts.ICCProfile,
	}
	seen := make(map[string]bool, len(fields))
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return invalid()
		}
		key, ok := token.(string)
		if !ok || seen[key] {
			return invalid()
		}
		destination, ok := fields[key]
		if !ok {
			return invalid()
		}
		seen[key] = true
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return invalid()
		}
		if err := json.Unmarshal(value, destination); err != nil {
			return invalid()
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') || len(seen) != len(fields) {
		return invalid()
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return invalid()
	}
	if facts.Contract != imageFactsContract || facts.EncoderVersion != imageFactsEncoderVersion ||
		facts.Width < 1 || facts.Height < 1 || facts.Width > maximumImageFactsAxis || facts.Height > maximumImageFactsAxis ||
		facts.Bands < 1 || facts.Bands > 8 || facts.Pages != 1 {
		return invalid()
	}
	return facts, nil
}

func (transformer *VIPSDerivativeTransformer) imageFacts(ctx context.Context, mode, path string, maximumBytes int64, maximumWidth, maximumHeight int) (imageFacts, error) {
	if err := ctx.Err(); err != nil {
		return imageFacts{}, err
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return imageFacts{}, derivativeFailure("media.temporary_storage", "media derivative temporary storage is unavailable", true)
	}
	threads := transformer.options.VIPSConcurrency
	if threads <= 0 {
		threads = 1
	}
	contents, err := transformer.runner.Run(ctx, transformer.options.VIPSHeaderCommand,
		"--image-facts-json-v1", mode, strconv.Itoa(threads), strconv.FormatInt(maximumBytes, 10),
		strconv.Itoa(maximumWidth), strconv.Itoa(maximumHeight), absolutePath)
	if err != nil {
		return imageFacts{}, classifyDerivativeCommandFailure(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return imageFacts{}, err
	}
	return parseImageFacts(contents)
}
