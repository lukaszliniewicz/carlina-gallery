package media

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
)

// RawCaptureMetadataContract identifies original EXIF tags, without timezone
// inference or LibRaw's normalized camera timestamp fallback.
const RawCaptureMetadataContract = "libraw-exif-capture-v1"
const maximumRawCaptureOutput = 4096
const invalidRawCaptureValue = "invalid"

var rawCaptureGrammars = map[string]*regexp.Regexp{
	"datetime_original":  regexp.MustCompile(`^[0-9]{4}:[0-9]{2}:[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}$`),
	"offset_original":    regexp.MustCompile(`^[+-][0-9]{2}:[0-9]{2}$`),
	"subsecond_original": regexp.MustCompile(`^[0-9]{1,18}$`),
}

func (inspector *VIPSInspector) rawCaptureMetadata(ctx context.Context, path string) (metadataValues, error) {
	output, err := inspector.runner.Run(ctx, inspector.options.RawCaptureMetadataCommand,
		"--capture-metadata", strconv.FormatInt(inspector.options.MaximumBytes, 10), path)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		return nil, classifyCommandFailure(ctx, err, output, "media.metadata_failed", "media capture metadata inspection failed", true)
	}
	values, err := parseRawCaptureMetadata(output)
	if err != nil {
		return nil, inspectFailure("media.metadata_failed", "media capture metadata inspection failed", true)
	}
	return values, nil
}

func parseRawCaptureMetadata(output []byte) (metadataValues, error) {
	if len(output) == 0 || len(output) > maximumRawCaptureOutput {
		return nil, fmt.Errorf("capture metadata exceeds bounds")
	}
	object, err := closedCaptureObject(output, []string{"contract", "fields"}, nil)
	if err != nil {
		return nil, err
	}
	var contract string
	if err := json.Unmarshal(object["contract"], &contract); err != nil || contract != RawCaptureMetadataContract {
		return nil, fmt.Errorf("capture metadata contract is invalid")
	}
	fields, err := closedCaptureObject(object["fields"], []string{"datetime_original", "offset_original", "subsecond_original"}, nil)
	if err != nil {
		return nil, err
	}
	values := make(metadataValues)
	for _, field := range []struct{ name, target string }{
		{"datetime_original", fieldDateTimeOriginal},
		{"offset_original", fieldOffsetTimeOriginal},
		{"subsecond_original", fieldSubSecTimeOriginal},
	} {
		entry, err := closedCaptureObject(fields[field.name], []string{"state"}, []string{"value"})
		if err != nil {
			return nil, err
		}
		var state string
		if err := json.Unmarshal(entry["state"], &state); err != nil {
			return nil, fmt.Errorf("capture metadata state is invalid")
		}
		rawValue, hasValue := entry["value"]
		if state != "present" && hasValue {
			return nil, fmt.Errorf("capture metadata value is unexpected")
		}
		switch state {
		case "absent":
		case "invalid", "ambiguous":
			values[field.target] = invalidRawCaptureValue
		case "present":
			var value string
			if !hasValue || json.Unmarshal(rawValue, &value) != nil || len(value) > 64 {
				return nil, fmt.Errorf("capture metadata value is invalid")
			}
			for _, character := range value {
				if character < 32 || character > 126 {
					return nil, fmt.Errorf("capture metadata value is invalid")
				}
			}
			if !rawCaptureGrammars[field.name].MatchString(value) {
				value = invalidRawCaptureValue
			}
			values[field.target] = value
		default:
			return nil, fmt.Errorf("capture metadata state is invalid")
		}
	}
	return values, nil
}

// closedCaptureObject rejects duplicate fields, unknown fields, nulls, missing
// required fields and trailing JSON before decoding any metadata strings.
func closedCaptureObject(data []byte, required, optional []string) (map[string]json.RawMessage, error) {
	return closedMetadataObject(data, required, optional, false)
}

func closedMetadataObject(data []byte, required, optional []string, allowNull bool) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, fmt.Errorf("capture metadata object is invalid")
	}
	allowed := make(map[string]bool, len(required)+len(optional))
	for _, name := range required {
		allowed[name] = true
	}
	for _, name := range optional {
		allowed[name] = true
	}
	result := make(map[string]json.RawMessage, len(allowed))
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		if err != nil || !ok || !allowed[name] || result[name] != nil {
			return nil, fmt.Errorf("capture metadata field is invalid")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil || (!allowNull && bytes.Equal(bytes.TrimSpace(value), []byte("null"))) {
			return nil, fmt.Errorf("capture metadata value is invalid")
		}
		result[name] = value
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, fmt.Errorf("capture metadata object is incomplete")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("capture metadata has trailing data")
	}
	for _, name := range required {
		if result[name] == nil {
			return nil, fmt.Errorf("capture metadata field is missing")
		}
	}
	return result, nil
}
