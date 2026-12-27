package jobs

import (
	"encoding/json"
	"fmt"
	"testing"
)

// exactProgressObject compares PostgreSQL jsonb output semantically. jsonb
// deliberately chooses its own whitespace formatting, so byte comparisons are
// not stable; decoding into int64 still rejects missing, extra, string, float,
// boolean, array, and object values.
func exactProgressObject(document []byte, want map[string]int64) error {
	var got map[string]json.RawMessage
	if err := json.Unmarshal(document, &got); err != nil || got == nil {
		return fmt.Errorf("must be a JSON object")
	}
	if len(got) != len(want) {
		return fmt.Errorf("field count = %d, want %d", len(got), len(want))
	}
	for name, expected := range want {
		raw, exists := got[name]
		if !exists {
			return fmt.Errorf("missing field %q", name)
		}
		var value int64
		if err := json.Unmarshal(raw, &value); err != nil {
			return fmt.Errorf("field %q must be an integer", name)
		}
		if value != expected {
			return fmt.Errorf("field %q = %d, want %d", name, value, expected)
		}
	}
	return nil
}

func TestExactProgressObject(t *testing.T) {
	t.Parallel()
	want := map[string]int64{"a": 1, "z": 2}
	for name, testCase := range map[string]struct {
		document string
		valid    bool
	}{
		"PostgreSQL jsonb spacing": {document: `{"a": 1, "z": 2}`, valid: true},
		"compact":                  {document: `{"a":1,"z":2}`, valid: true},
		"wrong value":              {document: `{"a":1,"z":3}`},
		"missing field":            {document: `{"a":1}`},
		"extra field":              {document: `{"a":1,"z":2,"other":3}`},
		"string value":             {document: `{"a":"1","z":2}`},
		"float value":              {document: `{"a":1.0,"z":2}`},
		"boolean value":            {document: `{"a":true,"z":2}`},
		"nested value":             {document: `{"a":{},"z":2}`},
		"array":                    {document: `[]`},
		"invalid":                  {document: `{"a":1`},
	} {
		t.Run(name, func(t *testing.T) {
			err := exactProgressObject([]byte(testCase.document), want)
			if (err == nil) != testCase.valid {
				t.Fatalf("exactProgressObject(%s) = %v, valid=%t", testCase.document, err, testCase.valid)
			}
		})
	}
}
