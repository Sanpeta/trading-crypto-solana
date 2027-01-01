package main

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

// fitsSchema fails the test if a message this service publishes has a field
// that schemas/v1 doesn't describe, lacks a required one, or has an unknown
// value where the schema lists them. CI validates the schemas themselves.
func fitsSchema(t *testing.T, stream, message string) {
	t.Helper()
	data, err := os.ReadFile("../schemas/v1/" + stream + ".schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Required   []string
		Properties map[string]struct {
			Enum []any
			Type any
		}
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(message), &fields); err != nil {
		t.Fatalf("%s: %v: %s", stream, err, message)
	}
	for _, name := range schema.Required {
		if _, ok := fields[name]; !ok {
			t.Errorf("%s: %q is missing: %s", stream, name, message)
		}
	}
	for name, v := range fields {
		p, known := schema.Properties[name]
		if !known {
			t.Errorf("%s: %q is not in the schema: %s", stream, name, message)
			continue
		}
		if p.Enum != nil && !slices.Contains(p.Enum, v) {
			t.Errorf("%s: %q can't be %v", stream, name, v)
		}
		_, isText := v.(string)
		_, isBool := v.(bool)
		if (p.Type == "string" && !isText) || (p.Type == "boolean" && !isBool) {
			t.Errorf("%s: %q must be a %v, got %v", stream, name, p.Type, v)
		}
	}
}
