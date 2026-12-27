package media

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

const validImageFactsJSON = `{"contract":"libvips-image-facts-v1","encoder_version":"vips-8.18.5","width":120,"height":80,"bands":3,"pages":1,"icc_profile":true}`

func TestParseImageFactsAcceptsClosedContractAndByteBoundary(t *testing.T) {
	t.Parallel()
	for _, contents := range []string{
		validImageFactsJSON,
		`{"icc_profile":false,"pages":1,"bands":8,"height":80,"width":120,"encoder_version":"vips-8.18.5","contract":"libvips-image-facts-v1"}`,
		validImageFactsJSON + strings.Repeat(" ", 4096-len(validImageFactsJSON)),
	} {
		facts, err := parseImageFacts([]byte(contents))
		if err != nil || facts.Width != 120 || facts.Height != 80 || facts.Pages != 1 || facts.EncoderVersion != "vips-8.18.5" {
			t.Fatalf("parseImageFacts(%d bytes) = %+v, %v", len(contents), facts, err)
		}
	}
}

func TestParseImageFactsRejectsMissingNullAndWrongTypes(t *testing.T) {
	t.Parallel()
	for _, field := range []struct {
		key   string
		value string
		wrong string
	}{
		{key: "contract", value: `"libvips-image-facts-v1"`, wrong: "1"},
		{key: "encoder_version", value: `"vips-8.18.5"`, wrong: "false"},
		{key: "width", value: "120", wrong: `"120"`},
		{key: "height", value: "80", wrong: "80.0"},
		{key: "bands", value: "3", wrong: "[]"},
		{key: "pages", value: "1", wrong: "{}"},
		{key: "icc_profile", value: "true", wrong: "1"},
	} {
		pair := `"` + field.key + `":` + field.value
		missing := strings.Replace(validImageFactsJSON, pair+",", "", 1)
		if missing == validImageFactsJSON {
			missing = strings.Replace(validImageFactsJSON, ","+pair, "", 1)
		}
		for name, contents := range map[string]string{
			"missing":    missing,
			"null":       strings.Replace(validImageFactsJSON, pair, `"`+field.key+`":null`, 1),
			"wrong type": strings.Replace(validImageFactsJSON, pair, `"`+field.key+`":`+field.wrong, 1),
		} {
			t.Run(field.key+"/"+name, func(t *testing.T) {
				assertInvalidImageFacts(t, contents)
			})
		}
	}
}

func TestParseImageFactsRejectsContractDriftAndUnboundedFacts(t *testing.T) {
	t.Parallel()
	for name, contents := range map[string]string{
		"empty":                "",
		"array":                "[]",
		"null":                 "null",
		"truncated":            validImageFactsJSON[:len(validImageFactsJSON)-1],
		"trailing object":      validImageFactsJSON + "{}",
		"trailing token":       validImageFactsJSON + " true",
		"trailing garbage":     validImageFactsJSON + "oops",
		"oversized":            validImageFactsJSON + strings.Repeat(" ", 4097-len(validImageFactsJSON)),
		"unknown":              strings.Replace(validImageFactsJSON, `"width":120`, `"width":120,"private_path":"/private/secret"`, 1),
		"duplicate":            strings.Replace(validImageFactsJSON, `"width":120`, `"width":120,"width":120`, 1),
		"escaped duplicate":    strings.Replace(validImageFactsJSON, `"width":120`, `"width":120,"\u0077idth":120`, 1),
		"contract":             strings.Replace(validImageFactsJSON, "libvips-image-facts-v1", "libvips-image-facts-v2", 1),
		"version":              strings.Replace(validImageFactsJSON, "vips-8.18.5", "vips-8.18.6", 1),
		"zero width":           strings.Replace(validImageFactsJSON, `"width":120`, `"width":0`, 1),
		"negative height":      strings.Replace(validImageFactsJSON, `"height":80`, `"height":-1`, 1),
		"integer overflow":     strings.Replace(validImageFactsJSON, `"width":120`, `"width":999999999999999999999999`, 1),
		"native axis overflow": strings.Replace(validImageFactsJSON, `"width":120`, `"width":2147483648`, 1),
		"zero bands":           strings.Replace(validImageFactsJSON, `"bands":3`, `"bands":0`, 1),
		"too many bands":       strings.Replace(validImageFactsJSON, `"bands":3`, `"bands":9`, 1),
		"zero pages":           strings.Replace(validImageFactsJSON, `"pages":1`, `"pages":0`, 1),
		"multiple pages":       strings.Replace(validImageFactsJSON, `"pages":1`, `"pages":2`, 1),
	} {
		t.Run(name, func(t *testing.T) { assertInvalidImageFacts(t, contents) })
	}
}

func assertInvalidImageFacts(t *testing.T, contents string) {
	t.Helper()
	_, err := parseImageFacts([]byte(contents))
	code, message, retryable := ClassifyDerivativeError(err)
	if err == nil || code != "media.tool_invalid" || !retryable || strings.Contains(message, "private") || strings.Contains(message, "secret") {
		t.Fatalf("parseImageFacts() error=%v code=%q message=%q retryable=%t", err, code, message, retryable)
	}
}

func TestImageFactsCommandCancellationAndSafeFailures(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{name: "native failure", err: errors.New("/private/secret/source.jpg: failed"), want: "media.derivative_encode"},
		{name: "unavailable executable", err: &exec.Error{Name: "/private/secret/helper", Err: exec.ErrNotFound}, want: "media.tool_unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			transformer := newDerivativeTestTransformer(t, commandRunnerFunc(func(context.Context, string, ...string) ([]byte, error) {
				return []byte("/private/secret"), test.err
			}))
			_, err := transformer.imageFacts(context.Background(), "decode", "synthetic.jpg", 1024, 100, 100)
			code, message, retryable := ClassifyDerivativeError(err)
			if code != test.want || !retryable || strings.Contains(message, "private") || strings.Contains(message, "secret") {
				t.Fatalf("imageFacts() error=%v code=%q message=%q retryable=%t", err, code, message, retryable)
			}
		})
	}
	for _, cancelDuringCommand := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		transformer := newDerivativeTestTransformer(t, commandRunnerFunc(func(context.Context, string, ...string) ([]byte, error) {
			calls++
			cancel()
			return []byte(validImageFactsJSON), nil
		}))
		if !cancelDuringCommand {
			cancel()
		}
		_, err := transformer.imageFacts(ctx, "decode", "synthetic.jpg", 1024, 100, 100)
		cancel()
		if !errors.Is(err, context.Canceled) || calls != boolDerivativeCount(cancelDuringCommand) {
			t.Fatalf("imageFacts() cancellation error=%v calls=%d during=%t", err, calls, cancelDuringCommand)
		}
	}
}

func TestImageFactsReceivesConfiguredThreadsAndIndependentBounds(t *testing.T) {
	t.Parallel()
	var command derivativeCommand
	transformer := newDerivativeTestTransformer(t, commandRunnerFunc(func(_ context.Context, name string, args ...string) ([]byte, error) {
		command = derivativeCommand{command: name, args: append([]string(nil), args...)}
		return []byte(validImageFactsJSON), nil
	}))
	transformer.options.VIPSConcurrency = 4
	_, err := transformer.imageFacts(context.Background(), "header", "synthetic.v", 1<<40, 120, 80)
	if err != nil || len(command.args) != 7 || command.command != "test-vipsheader" || command.args[0] != "--image-facts-json-v1" ||
		command.args[1] != "header" || command.args[2] != "4" || command.args[3] != "1099511627776" ||
		command.args[4] != "120" || command.args[5] != "80" {
		t.Fatalf("imageFacts() command=%+v error=%v", command, err)
	}
}

func TestDirectJPEGRequiresCompleteSourceValidationBeforeThumbnail(t *testing.T) {
	t.Parallel()
	for _, malformedResponse := range []bool{false, true} {
		calls := 0
		transformer := newDerivativeTestTransformer(t, commandRunnerFunc(func(_ context.Context, _ string, args ...string) ([]byte, error) {
			calls++
			if len(args) != 7 || args[0] != "--image-facts-json-v1" || args[1] != "oriented-decode" {
				t.Fatalf("source validation did not precede encoding: %v", args)
			}
			if malformedResponse {
				return []byte(`{"private_path":"/private/secret"}`), nil
			}
			return []byte("/private/secret: truncated input"), errors.New("decode failed")
		}))
		target := jpegContainDerivativeTarget()
		_, err := transformer.Transform(context.Background(), DerivativeRequest{
			Source: syntheticDerivativeSource(), Recipe: target.Recipe, Format: target.Format, Focal: target.Focal,
		})
		code, message, _ := ClassifyDerivativeError(err)
		wantCode := "media.derivative_encode"
		if malformedResponse {
			wantCode = "media.tool_invalid"
		}
		entries, readErr := os.ReadDir(transformer.options.TemporaryRoot)
		if err == nil || code != wantCode || calls != 1 || readErr != nil || len(entries) != 1 ||
			strings.Contains(message, "private") || strings.Contains(message, "secret") {
			t.Fatalf("Transform() error=%v code=%q calls=%d entries=%v read error=%v", err, code, calls, entries, readErr)
		}
	}
}

func TestDerivativeFactsRetainSourceOutputAndProfileChecks(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		mode        string
		replaceFrom string
		replaceTo   string
		want        string
	}{
		{name: "source mismatch", mode: "oriented-decode", replaceFrom: `"width":120`, replaceTo: `"width":119`, want: "media.source_dimensions"},
		{name: "output recipe width", mode: "decode", replaceFrom: `"width":100`, replaceTo: `"width":101`, want: "media.derivative_dimensions"},
		{name: "output recipe height", mode: "decode", replaceFrom: `"height":67`, replaceTo: `"height":101`, want: "media.derivative_dimensions"},
		{name: "output profile", mode: "decode", replaceFrom: `"icc_profile":true`, replaceTo: `"icc_profile":false`, want: "media.derivative_profile"},
		{name: "output version drift", mode: "decode", replaceFrom: "vips-8.18.5", replaceTo: "vips-8.18.6", want: "media.tool_invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := &batchCommandRunner{}
			transformer := newDerivativeTestTransformer(t, commandRunnerFunc(func(ctx context.Context, name string, args ...string) ([]byte, error) {
				contents, err := base.Run(ctx, name, args...)
				if len(args) == 7 && args[0] == "--image-facts-json-v1" && args[1] == test.mode && err == nil {
					contents = []byte(strings.Replace(string(contents), test.replaceFrom, test.replaceTo, 1))
				}
				return contents, err
			}))
			target := jpegContainDerivativeTarget()
			_, err := transformer.Transform(context.Background(), DerivativeRequest{
				Source: syntheticDerivativeSource(), Recipe: target.Recipe, Format: target.Format, Focal: target.Focal,
			})
			code, message, _ := ClassifyDerivativeError(err)
			if err == nil || code != test.want || strings.Contains(message, "private") {
				t.Fatalf("Transform() error=%v code=%q want=%q", err, code, test.want)
			}
		})
	}
}

func TestDerivativeOutputFactsPreserveNoUpscaleAndFullDecode(t *testing.T) {
	t.Parallel()
	for _, allowUpscale := range []bool{false, true} {
		base := &batchCommandRunner{}
		transformer := newDerivativeTestTransformer(t, commandRunnerFunc(func(ctx context.Context, name string, args ...string) ([]byte, error) {
			contents, err := base.Run(ctx, name, args...)
			if len(args) == 7 && args[0] == "--image-facts-json-v1" && args[1] == "decode" && err == nil {
				contents = []byte(strings.Replace(string(contents), `"width":100`, `"width":121`, 1))
			}
			return contents, err
		}))
		target := jpegContainDerivativeTarget()
		target.Recipe.Width, target.Recipe.Height, target.Recipe.AllowUpscale = 200, 200, allowUpscale
		output, err := transformer.Transform(context.Background(), DerivativeRequest{
			Source: syntheticDerivativeSource(), Recipe: target.Recipe, Format: target.Format, Focal: target.Focal,
		})
		if allowUpscale {
			if err != nil {
				t.Fatalf("allowed upscale error=%v", err)
			}
			if err := output.Reader.Close(); err != nil {
				t.Fatal(err)
			}
		} else if code, _, _ := ClassifyDerivativeError(err); err == nil || code != "media.derivative_dimensions" {
			t.Fatalf("forbidden upscale error=%v code=%q", err, code)
		}
	}
	base := &batchCommandRunner{}
	transformer := newDerivativeTestTransformer(t, commandRunnerFunc(func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) == 7 && args[0] == "--image-facts-json-v1" && args[1] == "decode" {
			return []byte("/private/secret: truncated output"), errors.New("decode failed")
		}
		return base.Run(ctx, name, args...)
	}))
	target := jpegContainDerivativeTarget()
	_, err := transformer.Transform(context.Background(), DerivativeRequest{
		Source: syntheticDerivativeSource(), Recipe: target.Recipe, Format: target.Format, Focal: target.Focal,
	})
	code, message, retryable := ClassifyDerivativeError(err)
	if err == nil || code != "media.derivative_encode" || !retryable || strings.Contains(message, "private") || strings.Contains(message, "secret") {
		t.Fatalf("incomplete output decode error=%v code=%q message=%q retryable=%t", err, code, message, retryable)
	}
}

func TestDerivativeFactsBoundEncodedBytesAndDecodedGeometry(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name               string
		maximumOutputBytes int64
		width              int
		trustHelper        bool
		want               string
	}{
		{name: "native encoded bound", maximumOutputBytes: 8, width: 100, want: "media.derivative_encode"},
		{name: "publication encoded bound", maximumOutputBytes: 8, width: 100, trustHelper: true, want: "media.derivative_output"},
		{name: "native geometry bound", maximumOutputBytes: 1024, width: 99, want: "media.derivative_encode"},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := &batchCommandRunner{}
			transformer := newDerivativeTestTransformer(t, commandRunnerFunc(func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if test.trustHelper && len(args) == 7 && args[0] == "--image-facts-json-v1" && args[1] == "decode" {
					return []byte(strings.Replace(strings.Replace(validImageFactsJSON, `"width":120`, `"width":100`, 1), `"height":80`, `"height":67`, 1)), nil
				}
				return base.Run(ctx, name, args...)
			}))
			transformer.options.MaximumOutputBytes = test.maximumOutputBytes
			target := jpegContainDerivativeTarget()
			target.Recipe.Width = test.width
			_, err := transformer.Transform(context.Background(), DerivativeRequest{
				Source: syntheticDerivativeSource(), Recipe: target.Recipe, Format: target.Format, Focal: target.Focal,
			})
			code, _, _ := ClassifyDerivativeError(err)
			if err == nil || code != test.want {
				t.Fatalf("bounded output error=%v code=%q want=%q", err, code, test.want)
			}
		})
	}
}
