package providers

import (
	"encoding/json"
	"strings"
)

var googleStatusCodes = map[string]bool{
	"INVALID_ARGUMENT": true, "FAILED_PRECONDITION": true, "NOT_FOUND": true, "PERMISSION_DENIED": true,
	"UNAUTHENTICATED": true, "RESOURCE_EXHAUSTED": true, "UNAVAILABLE": true, "INTERNAL": true, "DEADLINE_EXCEEDED": true,
}
var googleParameterHints = []string{"responseFormat", "responseMimeType", "responseSchema", "responseJsonSchema", "mediaResolution", "candidateCount", "temperature", "maxOutputTokens", "model", "location", "billing", "quota", "apiVersion", "schemaComplexity"}

// rejectionHints emits only closed vocabulary; no provider strings are retained.
func rejectionHints(body []byte) (string, []string) {
	var envelope struct {
		Error struct {
			Status  string `json:"status"`
			Message string `json:"message"`
			Details []struct {
				FieldViolations []struct {
					Field string `json:"field"`
				} `json:"fieldViolations"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return "", nil
	}
	status := ""
	if googleStatusCodes[envelope.Error.Status] {
		status = envelope.Error.Status
	}
	parts := []string{envelope.Error.Message}
	for _, detail := range envelope.Error.Details {
		for _, violation := range detail.FieldViolations {
			parts = append(parts, violation.Field)
		}
	}
	normalized := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(strings.Join(parts, " ")))
	hints := []string{}
	for _, hint := range googleParameterHints {
		matched := false
		if hint == "schemaComplexity" {
			matched = strings.Contains(normalized, "schema") && strings.Contains(normalized, "complex")
		} else {
			matched = strings.Contains(normalized, strings.ToLower(hint))
		}
		if matched {
			hints = append(hints, hint)
		}
	}
	return status, hints
}

// RejectionHints returns a fresh copy of closed, safe diagnostic vocabulary.
func (err *ProviderError) RejectionHints() (string, []string) {
	if err == nil {
		return "", nil
	}
	status := ""
	if googleStatusCodes[err.googleStatus] {
		status = err.googleStatus
	}
	hints := []string{}
	for _, known := range googleParameterHints {
		for _, hint := range err.parameterHints {
			if hint == known {
				hints = append(hints, known)
				break
			}
		}
	}
	return status, hints
}
