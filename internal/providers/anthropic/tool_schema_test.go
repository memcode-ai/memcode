package anthropic

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/wire"
)

// The SDK migration dumped memcode's FULL tool schema into ToolInputSchemaParam.Properties,
// producing a double-nested, draft-2020-12-invalid input_schema that Anthropic 400s on
// (`tools.0.custom.input_schema: JSON schema is invalid`). Lock the correct split.
func TestToolInputSchemaSplitsFullSchema(t *testing.T) {
	full := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"city": map[string]any{"type": "string"}},
		"required":             []any{"city"},
		"additionalProperties": false,
	}
	s := toolInputSchema(full)

	props, ok := s.Properties.(map[string]any)
	if !ok || props["city"] == nil {
		t.Fatalf("Properties must be the inner properties map, got %#v", s.Properties)
	}
	if _, leaked := props["type"]; leaked {
		t.Fatal("the full schema leaked into Properties (the double-nesting bug)")
	}
	if len(s.Required) != 1 || s.Required[0] != "city" {
		t.Fatalf("Required must be extracted from the schema, got %v", s.Required)
	}
	if s.ExtraFields["additionalProperties"] != false {
		t.Fatalf("other schema keywords must ride ExtraFields, got %v", s.ExtraFields)
	}

	// The marshaled wire must be a valid object schema: type=object, properties holding
	// `city` directly (NOT a nested {type,properties,required}).
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatal(err)
	}
	if wire["type"] != "object" {
		t.Fatalf("wire input_schema must be type=object: %s", b)
	}
	wp, _ := wire["properties"].(map[string]any)
	if _, doubled := wp["type"]; doubled {
		t.Fatalf("double-nested properties on the wire (the bug): %s", b)
	}
	if wp["city"] == nil {
		t.Fatalf("properties must hold the real fields: %s", b)
	}
}

// A schema with two or more extra JSON-Schema keywords must serialize to the
// same bytes every time: the tools are part of the cached prefix, and the SDK's
// ExtraFields map wrote them in random order (a cache miss per reordering).
func TestToolInputSchemaDeterministicWithExtraKeys(t *testing.T) {
	m := map[string]any{"type": "object",
		"properties":           map[string]any{"a": map[string]any{"type": "string"}},
		"required":             []any{"a"},
		"additionalProperties": false, "$defs": map[string]any{"x": map[string]any{"type": "number"}},
		"description": "d", "title": "t"}
	first, err := json.Marshal(toolInputSchema(m))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		b, _ := json.Marshal(toolInputSchema(m))
		if string(b) != string(first) {
			t.Fatalf("serialization %d differs:\n%s\n%s", i, first, b)
		}
	}
	var back map[string]any
	if err := json.Unmarshal(first, &back); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"type", "properties", "required", "additionalProperties", "$defs", "description", "title"} {
		if _, ok := back[k]; !ok {
			t.Fatalf("schema lost %q: %s", k, first)
		}
	}
}

// The deterministic schema survives the full request encoding.
func TestToolInputSchemaOverrideInRequest(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}},
		"additionalProperties": false, "description": "d"}
	w := buildWire(wire.Request{Model: "m", Tools: []wire.ToolDef{{Name: "t", InputSchema: schema}},
		Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}}}, 100, false, "")
	b, err := json.Marshal(wireToParams(w))
	if err != nil {
		t.Fatal(err)
	}
	want := `"input_schema":{"additionalProperties":false,"description":"d","properties":{"a":{"type":"string"}},"type":"object"}`
	if !strings.Contains(string(b), want) {
		t.Fatalf("request body lacks the sorted schema:\n%s", b)
	}
}
