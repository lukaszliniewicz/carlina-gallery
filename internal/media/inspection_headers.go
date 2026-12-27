package media

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photodetails"
)

const (
	vipsInspectionHeaderContract = "libvips-inspection-header-v2"
	// Three blocks of a MiB in base64, and the fields.
	maximumInspectionHeaderOutput = 64*1024 + 4<<20
)

func (inspector *VIPSInspector) inspectionHeaderFields(ctx context.Context, path string, raw bool) (metadataValues, photodetails.Blocks, error) {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return nil, photodetails.Blocks{}, inspectFailure("media.temporary_storage", "media inspection temporary storage is unavailable", true)
	}
	mode := "raster"
	if raw {
		mode = "raw"
	}
	output, err := inspector.runner.Run(ctx, inspector.options.VIPSHeaderCommand,
		"--inspection-json-v1", mode, strconv.FormatInt(inspector.options.MaximumBytes, 10), absolutePath)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, photodetails.Blocks{}, ctxErr
	}
	if err != nil {
		return nil, photodetails.Blocks{}, classifyCommandFailure(ctx, err, output, "media.metadata_failed", "media header inspection failed", true)
	}
	fields, blocks, err := parseVIPSInspectionHeaderJSON(output)
	if err != nil {
		return nil, photodetails.Blocks{}, inspectFailure("media.metadata_failed", "media header inspection failed", true)
	}
	if raw {
		for _, field := range []string{fieldDateTimeOriginal, fieldOffsetTimeOriginal, fieldSubSecTimeOriginal} {
			if _, present := fields[field]; present {
				return nil, photodetails.Blocks{}, inspectFailure("media.metadata_failed", "media header inspection failed", true)
			}
		}
	}
	return fields, blocks, nil
}

func parseVIPSInspectionHeaderJSON(output []byte) (fields metadataValues, blocks photodetails.Blocks, err error) {
	if len(output) == 0 || len(output) > maximumInspectionHeaderOutput || !utf8.Valid(output) {
		return nil, blocks, errors.New("inspection header payload is invalid")
	}
	root, err := closedMetadataObject(output, []string{"contract", "fields", "blocks"}, nil, false)
	if err != nil {
		return nil, blocks, err
	}
	var contract string
	if err := json.Unmarshal(root["contract"], &contract); err != nil || contract != vipsInspectionHeaderContract {
		return nil, blocks, errors.New("inspection header contract is invalid")
	}
	keys := inspectionHeaderFieldNames()
	encodedFields, err := closedMetadataObject(root["fields"], keys, nil, true)
	if err != nil {
		return nil, blocks, err
	}
	fields = make(metadataValues, len(keys))
	for _, key := range keys {
		encoded := encodedFields[key]
		if strings.TrimSpace(string(encoded)) == "null" {
			continue
		}
		var value string
		if err := json.Unmarshal(encoded, &value); err != nil {
			return nil, blocks, err
		}
		fields[key] = value
	}
	encodedBlocks, err := closedMetadataObject(root["blocks"], []string{"exif", "xmp", "iptc"}, nil, true)
	if err != nil {
		return nil, blocks, err
	}
	return fields, blocks, errors.Join(
		json.Unmarshal(encodedBlocks["exif"], &blocks.EXIF), json.Unmarshal(encodedBlocks["xmp"], &blocks.XMP),
		json.Unmarshal(encodedBlocks["iptc"], &blocks.IPTC))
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
