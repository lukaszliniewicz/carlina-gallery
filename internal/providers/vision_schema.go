package providers

import (
	"bytes"
	"encoding/json"
	"strconv"
	"unicode/utf8"
)

// validatedVisionSchema builds a bounded wire-only subset. The immutable
// canonical manifest and the local validators retain all original rules.
func validatedVisionSchema(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(raw) == 0 || len(raw) > maximumVisionFieldBytes || !utf8.Valid(raw) || !json.Valid(raw) || len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, invalidVisionRequest()
	}
	scan := json.NewDecoder(bytes.NewReader(raw))
	scan.UseNumber()
	if err := scanVisionSchemaJSON(scan, 0); err != nil {
		return nil, invalidVisionRequest()
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value map[string]any
	if decoder.Decode(&value) != nil || value["type"] != "object" {
		return nil, invalidVisionRequest()
	}
	result, err := compactVisionSchema(value, 0)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(result)
	if err != nil || len(encoded) > maximumVisionFieldBytes {
		return nil, invalidVisionRequest()
	}
	return encoded, nil
}
func scanVisionSchemaJSON(decoder *json.Decoder, depth int) error {
	if depth > 64 {
		return invalidVisionRequest()
	}
	token, err := decoder.Token()
	if err != nil {
		return invalidVisionRequest()
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delimiter {
	case '{':
		seen := map[string]bool{}
		for decoder.More() {
			key, err := decoder.Token()
			name, ok := key.(string)
			if err != nil || !ok || seen[name] {
				return invalidVisionRequest()
			}
			seen[name] = true
			if err = scanVisionSchemaJSON(decoder, depth+1); err != nil {
				return err
			}
		}
		end, err := decoder.Token()
		if err != nil || end != json.Delim('}') {
			return invalidVisionRequest()
		}
	case '[':
		for decoder.More() {
			if err := scanVisionSchemaJSON(decoder, depth+1); err != nil {
				return err
			}
		}
		end, err := decoder.Token()
		if err != nil || end != json.Delim(']') {
			return invalidVisionRequest()
		}
	default:
		return invalidVisionRequest()
	}
	return nil
}

func compactVisionSchema(input map[string]any, depth int) (map[string]any, error) {
	if depth > 24 || len(input) == 0 {
		return nil, invalidVisionRequest()
	}
	_, one := input["oneOf"]
	_, anyOf := input["anyOf"]
	_, constant := input["const"]
	_, enum := input["enum"]
	if one && anyOf || constant && enum {
		return nil, invalidVisionRequest()
	}
	out := make(map[string]any, len(input))
	for key, value := range input {
		switch key {
		case "type":
			valid := func(v any) bool {
				s, ok := v.(string)
				if !ok {
					return false
				}
				switch s {
				case "object", "array", "string", "number", "integer", "boolean", "null":
					return true
				}
				return false
			}
			if union, ok := value.([]any); ok {
				if len(union) != 2 || !valid(union[0]) || union[0] == "null" || union[1] != "null" {
					return nil, invalidVisionRequest()
				}
			} else if !valid(value) {
				return nil, invalidVisionRequest()
			}
			out[key] = value
		case "properties":
			props, ok := value.(map[string]any)
			if !ok {
				return nil, invalidVisionRequest()
			}
			projected := make(map[string]any, len(props))
			for name, raw := range props {
				node, ok := raw.(map[string]any)
				if !ok || name == "" {
					return nil, invalidVisionRequest()
				}
				child, err := compactVisionSchema(node, depth+1)
				if err != nil {
					return nil, err
				}
				projected[name] = child
			}
			out[key] = projected
		case "items":
			node, ok := value.(map[string]any)
			if !ok {
				return nil, invalidVisionRequest()
			}
			child, err := compactVisionSchema(node, depth+1)
			if err != nil {
				return nil, err
			}
			out[key] = child
		case "oneOf", "anyOf":
			values, ok := value.([]any)
			if !ok || len(values) == 0 {
				return nil, invalidVisionRequest()
			}
			branches := make([]any, 0, len(values))
			for _, raw := range values {
				node, ok := raw.(map[string]any)
				if !ok {
					return nil, invalidVisionRequest()
				}
				child, err := compactVisionSchema(node, depth+1)
				if err != nil {
					return nil, err
				}
				branches = append(branches, child)
			}
			out["anyOf"] = branches
		case "const":
			text, ok := value.(string)
			if !ok {
				return nil, invalidVisionRequest()
			}
			out["enum"] = []string{text}
		case "enum", "required":
			values, ok := value.([]any)
			if !ok {
				return nil, invalidVisionRequest()
			}
			for _, v := range values {
				if _, ok := v.(string); !ok {
					return nil, invalidVisionRequest()
				}
			}
			if key != "enum" || len(values) <= 8 {
				out[key] = values
			}
		case "description":
			if _, ok := value.(string); !ok {
				return nil, invalidVisionRequest()
			}
			out[key] = value
		case "additionalProperties":
			if value != false {
				return nil, invalidVisionRequest()
			}
			out[key] = value
		case "minimum", "maximum":
			n, ok := value.(json.Number)
			if !ok {
				return nil, invalidVisionRequest()
			}
			if _, err := strconv.ParseFloat(n.String(), 64); err != nil {
				return nil, invalidVisionRequest()
			}
		case "minLength", "maxLength", "minItems", "maxItems":
			n, ok := value.(json.Number)
			if !ok {
				return nil, invalidVisionRequest()
			}
			v, err := strconv.ParseInt(n.String(), 10, 64)
			if err != nil || v < 0 {
				return nil, invalidVisionRequest()
			}
		default:
			return nil, invalidVisionRequest()
		}
	}
	if _, typed := out["type"]; !typed && !one && !anyOf {
		return nil, invalidVisionRequest()
	}
	return out, nil
}
