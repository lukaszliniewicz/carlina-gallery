package setup

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	maximumDocumentBytes = 1 << 20
	maximumPathBytes     = 4096
	maximumLabelBytes    = 200
	maximumOriginBytes   = 512
	maximumIDBytes       = 128
)

var (
	identifierPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,127}$`)
	keyIDPattern      = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,127}$`)
	revisionPattern   = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	lowerHexPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	mediaIDPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9._:+-]{0,199}$`)
)

// decodeJSONObject decodes exactly one JSON object while rejecting duplicate
// keys, unknown fields at the caller boundary, and trailing values. Nested
// objects are decoded with this same helper by their owning parser.
func decodeJSONObject(document []byte) (map[string]json.RawMessage, error) {
	if len(document) == 0 || len(document) > maximumDocumentBytes || !utf8.Valid(document) {
		return nil, errors.New("invalid JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(document))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, errors.New("invalid JSON object")
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, tokenErr := decoder.Token()
		name, ok := token.(string)
		if tokenErr != nil || !ok || name == "" {
			return nil, errors.New("invalid JSON object")
		}
		if _, duplicate := fields[name]; duplicate {
			return nil, errors.New("invalid JSON object")
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return nil, errors.New("invalid JSON object")
		}
		fields[name] = raw
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') {
		return nil, errors.New("invalid JSON object")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("invalid JSON object")
	}
	return fields, nil
}

func decodeJSONArray(document json.RawMessage, maximum int) ([]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(document))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('[') {
		return nil, errors.New("invalid JSON array")
	}
	values := make([]json.RawMessage, 0)
	for decoder.More() {
		if len(values) == maximum {
			return nil, errors.New("invalid JSON array")
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return nil, errors.New("invalid JSON array")
		}
		values = append(values, raw)
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim(']') {
		return nil, errors.New("invalid JSON array")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("invalid JSON array")
	}
	return values, nil
}

func decodeValue(raw json.RawMessage, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(target); err != nil {
		return errors.New("invalid JSON value")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("invalid JSON value")
	}
	return nil
}

func exactFields(fields map[string]json.RawMessage, names ...string) bool {
	if len(fields) != len(names) {
		return false
	}
	for _, name := range names {
		if _, ok := fields[name]; !ok {
			return false
		}
	}
	return true
}

func canonicalDigest(domain string, value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(append([]byte(domain), encoded...))
	return hex.EncodeToString(digest[:]), nil
}

func sha256Hex(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func validDigest(value string) bool {
	return lowerHexPattern.MatchString(value)
}

func validOperationID(value string) bool {
	if len(value) != 36 || value == "00000000-0000-0000-0000-000000000000" ||
		value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return false
	}
	for index := range value {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			continue
		}
		if value[index] < '0' || value[index] > '9' {
			if value[index] < 'a' || value[index] > 'f' {
				return false
			}
		}
	}
	// UUID versions 1 through 8 are assigned or reserved in current RFC 9562
	// practice. Rejecting zero keeps operation identity out of the nil/invalid
	// namespace while permitting the modern v7/v8 forms setup may generate.
	if value[14] < '1' || value[14] > '8' {
		return false
	}
	return value[19] == '8' || value[19] == '9' || value[19] == 'a' || value[19] == 'b'
}

func validLocalRootID(value string) bool {
	return len(value) <= 64 && identifierPattern.MatchString(value)
}

func validKeyID(value string) bool {
	return len(value) <= maximumIDBytes && keyIDPattern.MatchString(value)
}

func validRevision(value string) bool {
	return revisionPattern.MatchString(value)
}

func validMediaStackIdentity(value string) bool {
	return len(value) <= 200 && mediaIDPattern.MatchString(value)
}

func validLabel(value string) bool {
	return value != "" && len(value) <= maximumLabelBytes && utf8.ValidString(value) &&
		strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\r\n\x00")
}

func canonicalStringSlice(values []string) bool {
	for index, value := range values {
		if index > 0 && values[index-1] >= value {
			return false
		}
	}
	return true
}
