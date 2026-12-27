// Package settings owns database-authoritative runtime configuration revisions
// and secret metadata. It deliberately exposes only safe projections: no
// envelope fields, credential key IDs, ciphertext, or plaintext are returned
// from normal reads.
package settings

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maximumDocumentBytes  = 65536
	maximumDocumentDepth  = 32
	maximumObjectMembers  = 256
	maximumArrayMembers   = 1024
	maximumNumberExponent = 4096
)

var (
	ErrForbidden    = errors.New("settings operation is not permitted")
	ErrConflict     = errors.New("settings state conflicts with the request")
	ErrInactive     = errors.New("runtime configuration is inactive")
	ErrInvalidInput = errors.New("settings input is invalid")
	ErrNotFound     = errors.New("settings record was not found")
	ErrRuntimeUse   = errors.New("runtime configuration callback failed")
)

// CanonicalDocument is a bounded, deterministic JSON object. Its bytes remain
// private so repository callers cannot pair a digest with altered JSON.
type CanonicalDocument struct {
	encoded []byte
	digest  string
}

func (document CanonicalDocument) JSON() []byte {
	return append([]byte(nil), document.encoded...)
}

func (document CanonicalDocument) Digest() string {
	return document.digest
}

// CanonicalizeTypedDocument is the normal repository entry point. Callers
// construct a typed, safe document; arbitrary request JSON belongs in a later
// API DTO layer and must not be passed through unchecked.
func CanonicalizeTypedDocument(value any) (CanonicalDocument, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return CanonicalDocument{}, fmt.Errorf("%w: encode typed document", ErrInvalidInput)
	}
	return canonicalizeDocument(raw, true)
}

// CanonicalizeDocumentJSON validates one bounded JSON object and returns its
// stable compact form. It is useful to trusted migration/import code and tests;
// it does not make arbitrary browser JSON a supported settings contract.
func CanonicalizeDocumentJSON(raw []byte) (CanonicalDocument, error) {
	return canonicalizeDocument(raw, true)
}

func canonicalizeDocument(raw []byte, requireObject bool) (CanonicalDocument, error) {
	if len(raw) < 2 || len(raw) > maximumDocumentBytes || !utf8.Valid(raw) {
		return CanonicalDocument{}, fmt.Errorf("%w: document must be valid UTF-8 and at most %d bytes", ErrInvalidInput, maximumDocumentBytes)
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	value, err := decodeCanonicalJSONValue(decoder, 1)
	if err != nil {
		return CanonicalDocument{}, err
	}
	if requireObject {
		if _, ok := value.(map[string]any); !ok {
			return CanonicalDocument{}, fmt.Errorf("%w: document must be a JSON object", ErrInvalidInput)
		}
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return CanonicalDocument{}, fmt.Errorf("%w: document must contain one JSON value", ErrInvalidInput)
		}
		return CanonicalDocument{}, fmt.Errorf("%w: document has trailing data", ErrInvalidInput)
	}
	var builder strings.Builder
	builder.Grow(len(raw))
	if err := appendCanonicalJSON(&builder, value); err != nil {
		return CanonicalDocument{}, err
	}
	encoded := []byte(builder.String())
	if len(encoded) < 2 || len(encoded) > maximumDocumentBytes {
		return CanonicalDocument{}, fmt.Errorf("%w: canonical document exceeds %d bytes", ErrInvalidInput, maximumDocumentBytes)
	}
	digest := sha256.Sum256(encoded)
	return CanonicalDocument{encoded: encoded, digest: hex.EncodeToString(digest[:])}, nil
}

func decodeCanonicalJSONValue(decoder *json.Decoder, depth int) (any, error) {
	if depth > maximumDocumentDepth {
		return nil, fmt.Errorf("%w: document nesting exceeds %d levels", ErrInvalidInput, maximumDocumentDepth)
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, fmt.Errorf("%w: invalid JSON document", ErrInvalidInput)
	}
	switch typed := token.(type) {
	case json.Delim:
		switch typed {
		case '{':
			object := make(map[string]any)
			for decoder.More() {
				if len(object) >= maximumObjectMembers {
					return nil, fmt.Errorf("%w: document object exceeds %d members", ErrInvalidInput, maximumObjectMembers)
				}
				keyToken, keyErr := decoder.Token()
				if keyErr != nil {
					return nil, fmt.Errorf("%w: invalid JSON object key", ErrInvalidInput)
				}
				key, ok := keyToken.(string)
				if !ok || !utf8.ValidString(key) {
					return nil, fmt.Errorf("%w: invalid JSON object key", ErrInvalidInput)
				}
				if _, duplicate := object[key]; duplicate {
					return nil, fmt.Errorf("%w: duplicate JSON object key", ErrInvalidInput)
				}
				child, childErr := decodeCanonicalJSONValue(decoder, depth+1)
				if childErr != nil {
					return nil, childErr
				}
				object[key] = child
			}
			end, endErr := decoder.Token()
			if endErr != nil || end != json.Delim('}') {
				return nil, fmt.Errorf("%w: invalid JSON object", ErrInvalidInput)
			}
			return object, nil
		case '[':
			array := make([]any, 0)
			for decoder.More() {
				if len(array) >= maximumArrayMembers {
					return nil, fmt.Errorf("%w: document array exceeds %d members", ErrInvalidInput, maximumArrayMembers)
				}
				child, childErr := decodeCanonicalJSONValue(decoder, depth+1)
				if childErr != nil {
					return nil, childErr
				}
				array = append(array, child)
			}
			end, endErr := decoder.Token()
			if endErr != nil || end != json.Delim(']') {
				return nil, fmt.Errorf("%w: invalid JSON array", ErrInvalidInput)
			}
			return array, nil
		default:
			return nil, fmt.Errorf("%w: invalid JSON delimiter", ErrInvalidInput)
		}
	case string, bool, nil:
		return typed, nil
	case json.Number:
		if _, err := canonicalJSONNumber(string(typed)); err != nil {
			return nil, err
		}
		return typed, nil
	default:
		return nil, fmt.Errorf("%w: unsupported JSON value", ErrInvalidInput)
	}
}

func appendCanonicalJSON(builder *strings.Builder, value any) error {
	switch typed := value.(type) {
	case nil:
		builder.WriteString("null")
	case bool:
		if typed {
			builder.WriteString("true")
		} else {
			builder.WriteString("false")
		}
	case string:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return fmt.Errorf("%w: encode JSON string", ErrInvalidInput)
		}
		builder.Write(encoded)
	case json.Number:
		number, err := canonicalJSONNumber(string(typed))
		if err != nil {
			return err
		}
		builder.WriteString(number)
	case []any:
		builder.WriteByte('[')
		for index, child := range typed {
			if index > 0 {
				builder.WriteByte(',')
			}
			if err := appendCanonicalJSON(builder, child); err != nil {
				return err
			}
		}
		builder.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		builder.WriteByte('{')
		for index, key := range keys {
			if index > 0 {
				builder.WriteByte(',')
			}
			encodedKey, err := json.Marshal(key)
			if err != nil {
				return fmt.Errorf("%w: encode JSON object key", ErrInvalidInput)
			}
			builder.Write(encodedKey)
			builder.WriteByte(':')
			if err := appendCanonicalJSON(builder, typed[key]); err != nil {
				return err
			}
		}
		builder.WriteByte('}')
	default:
		return fmt.Errorf("%w: unsupported JSON value", ErrInvalidInput)
	}
	return nil
}

// canonicalJSONNumber normalizes syntactically valid JSON numbers as exact
// decimal values. It avoids float conversion, so 1, 1.0, and 1e0 share a
// digest without allowing non-finite values or unbounded exponent expansion.
func canonicalJSONNumber(value string) (string, error) {
	negative := false
	if strings.HasPrefix(value, "-") {
		negative = true
		value = value[1:]
	}
	mantissa := value
	exponent := int64(0)
	if index := strings.IndexAny(value, "eE"); index >= 0 {
		mantissa = value[:index]
		rawExponent := value[index+1:]
		parsed, err := strconv.ParseInt(rawExponent, 10, 32)
		if err != nil || parsed < -maximumNumberExponent || parsed > maximumNumberExponent {
			return "", fmt.Errorf("%w: JSON number exponent is out of bounds", ErrInvalidInput)
		}
		exponent = parsed
	}
	integer, fraction, hasFraction := strings.Cut(mantissa, ".")
	if integer == "" || (hasFraction && fraction == "") {
		return "", fmt.Errorf("%w: invalid JSON number", ErrInvalidInput)
	}
	digits := integer + fraction
	leading := len(digits) - len(strings.TrimLeft(digits, "0"))
	if leading == len(digits) {
		return "0", nil
	}
	digits = digits[leading:]
	decimalIndex := int64(len(integer)-leading) + exponent
	digits = strings.TrimRight(digits, "0")
	if digits == "" {
		return "0", nil
	}
	var result strings.Builder
	if negative {
		result.WriteByte('-')
	}
	switch {
	case decimalIndex <= 0:
		if -decimalIndex+int64(len(digits))+2 > maximumDocumentBytes {
			return "", fmt.Errorf("%w: canonical JSON number is too large", ErrInvalidInput)
		}
		result.WriteString("0.")
		result.WriteString(strings.Repeat("0", int(-decimalIndex)))
		result.WriteString(digits)
	case decimalIndex >= int64(len(digits)):
		if decimalIndex+1 > maximumDocumentBytes {
			return "", fmt.Errorf("%w: canonical JSON number is too large", ErrInvalidInput)
		}
		result.WriteString(digits)
		result.WriteString(strings.Repeat("0", int(decimalIndex-int64(len(digits)))))
	default:
		result.WriteString(digits[:decimalIndex])
		result.WriteByte('.')
		result.WriteString(digits[decimalIndex:])
	}
	return result.String(), nil
}
