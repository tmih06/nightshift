package api_test

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// readBySchema reads value knowing only the document's schema, and lists what
// it holds that the schema does not allow.
func readBySchema(spec, schema object, value any, where string) []string {
	if ref := asText(schema["$ref"]); ref != "" {
		schema = dig(spec, "components", "schemas", strings.TrimPrefix(ref, "#/components/schemas/"))
	}
	wrong := []string{fmt.Sprintf("%s: %v is not the %v the schema says", where, value, schema["type"])}
	switch asText(schema["type"]) {
	case "object":
		fields, ok := value.(map[string]any)
		if !ok {
			return wrong
		}
		return readObject(spec, schema, fields, where)
	case "array":
		items, ok := value.([]any)
		if !ok {
			return wrong
		}
		var bad []string
		for i, item := range items {
			bad = append(bad, readBySchema(spec, asObject(schema["items"]), item, fmt.Sprintf("%s[%d]", where, i))...)
		}
		return bad
	case "string":
		text, ok := value.(string)
		if !ok {
			return wrong
		}
		if schema["format"] == "date-time" {
			if _, err := time.Parse(time.RFC3339, text); err != nil {
				return []string{where + ": " + err.Error()}
			}
		}
		if allowed, listed := schema["enum"].([]any); listed && !slices.Contains(allowed, value) {
			return []string{fmt.Sprintf("%s: %q is not one of %v", where, text, allowed)}
		}
	case "integer":
		if n, ok := value.(float64); !ok || n != math.Trunc(n) {
			return wrong
		}
	case "number":
		if _, ok := value.(float64); !ok {
			return wrong
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return wrong
		}
	default:
		return []string{where + ": the schema gives no type"}
	}
	return nil
}

func readObject(spec, schema object, fields map[string]any, where string) []string {
	var bad []string
	required, ok := schema["required"].([]any)
	if ok {
		for _, name := range required {
			if _, present := fields[asText(name)]; !present {
				bad = append(bad, fmt.Sprintf("%s: %v is missing", where, name))
			}
		}
	}
	if schema["additionalProperties"] == true {
		return bad
	}
	props := asObject(schema["properties"])
	for name, value := range fields {
		prop := asObject(props[name])
		if prop == nil {
			bad = append(bad, where+": "+name+" is not in the schema")
			continue
		}
		bad = append(bad, readBySchema(spec, prop, value, where+"."+name)...)
	}
	return bad
}

// TestSessionThreadFixtureDecodesBySchema reads a thread as the services wrote
// it (internal/services/runs checks that they still do) with nothing but the
// schema: no Go wire type takes part.
func TestSessionThreadFixtureDecodesBySchema(t *testing.T) {
	raw, err := os.ReadFile("testdata/session-thread.json")
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	spec := loadSpec(t)
	schema := object{"$ref": "#/components/schemas/SessionThread"}
	for _, why := range readBySchema(spec, schema, document, "thread") {
		t.Error(why)
	}
	document["surprise"] = true
	if len(readBySchema(spec, schema, document, "thread")) == 0 {
		t.Error("the reader accepts what the schema does not describe")
	}
}
