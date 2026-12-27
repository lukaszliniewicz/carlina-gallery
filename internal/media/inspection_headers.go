package media

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	vipsInspectionHeaderContract  = "libvips-inspection-header-v1"
	maximumInspectionHeaderOutput = 64 * 1024
)

func (inspector *VIPSInspector) inspectionHeaderFields(ctx context.Context, path string, raw bool) (metadataValues, error) {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return nil, inspectFailure("media.temporary_storage", "media inspection temporary storage is unavailable", true)
	}
	mode := "raster"
	if raw {
		mode = "raw"
	}
	output, err := inspector.runner.Run(ctx, inspector.options.VIPSHeaderCommand,
		"--inspection-json-v1", mode, strconv.FormatInt(inspector.options.MaximumBytes, 10), absolutePath)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		return nil, classifyCommandFailure(ctx, err, "media.metadata_failed", "media header inspection failed", true)
	}
	fields, err := parseVIPSInspectionHeaderJSON(output)
	if err != nil {
		return nil, inspectFailure("media.metadata_failed", "media header inspection failed", true)
	}
	if raw {
		for _, field := range []string{fieldDateTimeOriginal, fieldOffsetTimeOriginal, fieldSubSecTimeOriginal} {
			if _, present := fields[field]; present {
				return nil, inspectFailure("media.metadata_failed", "media header inspection failed", true)
			}
		}
	}
	return fields, nil
}

func parseVIPSInspectionHeaderJSON(output []byte) (metadataValues, error) {
	if len(output) == 0 || len(output) > maximumInspectionHeaderOutput || !utf8.Valid(output) {
		return nil, errors.New("inspection header payload is invalid")
	}
	root, err := closedMetadataObject(output, []string{"contract", "fields"}, nil, false)
	if err != nil {
		return nil, err
	}
	var contract string
	if err := json.Unmarshal(root["contract"], &contract); err != nil || contract != vipsInspectionHeaderContract {
		return nil, errors.New("inspection header contract is invalid")
	}
	keys := inspectionHeaderFieldNames()
	encodedFields, err := closedMetadataObject(root["fields"], keys, nil, true)
	if err != nil {
		return nil, err
	}
	fields := make(metadataValues, len(keys))
	for _, key := range keys {
		encoded := encodedFields[key]
		if strings.TrimSpace(string(encoded)) == "null" {
			continue
		}
		var value string
		if err := json.Unmarshal(encoded, &value); err != nil {
			return nil, err
		}
		fields[key] = value
	}
	return fields, nil
}

func inspectionHeaderFieldNames() []string {
	fields := []string{"width", "height", "bands", "interpretation", "n-pages", "orientation"}
	return append(fields, allowlistedMetadataFields...)
}

func positiveInspectionHeader(fields metadataValues, name string) (int, bool, error) {
	value, found := fields[name]
	if !found {
		return 0, false, nil
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed < 1 {
		return 0, false, inspectFailure("media.metadata_failed", "media header inspection failed", true)
	}
	return parsed, true, nil
}

func requiredPositiveInspectionHeader(fields metadataValues, name string) (int, error) {
	value, found, err := positiveInspectionHeader(fields, name)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, inspectFailure("media.metadata_failed", "media header inspection failed", true)
	}
	return value, nil
}
