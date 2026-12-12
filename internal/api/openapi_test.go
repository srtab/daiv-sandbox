package api

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func openAPIDoc(t *testing.T) map[string]any {
	t.Helper()
	b, err := OpenAPI("1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestOpenAPIParses(t *testing.T) {
	doc := openAPIDoc(t)
	if doc["openapi"] != "3.1.0" {
		t.Errorf("openapi = %v", doc["openapi"])
	}
	if info := doc["info"].(map[string]any); info["version"] != "1.0.0" {
		t.Errorf("info.version = %v", info["version"])
	}
}

func TestRoutesReferToDumpedSchemas(t *testing.T) {
	dump := loadDump(t)
	for _, r := range Routes {
		for _, name := range []string{r.Request, r.Response} {
			if _, ok := dump[name]; name != "" && !ok {
				t.Errorf("%s %s: %q is not in the dump", r.Method, r.Path, name)
			}
		}
	}
}

func TestOpenAPIRefsResolve(t *testing.T) {
	doc := openAPIDoc(t)
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if ref, ok := x["$ref"].(string); ok {
				name, found := strings.CutPrefix(ref, "#/components/schemas/")
				if _, ok := schemas[name]; !found || !ok {
					t.Errorf("unresolved $ref %q", ref)
				}
			}
			for _, c := range x {
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	walk(doc)
	if _, ok := doc["components"].(map[string]any)["securitySchemes"].(map[string]any)["APIKeyHeader"]; !ok {
		t.Error("APIKeyHeader security scheme missing")
	}
}

func TestOpenAPIDeclaresPathParameters(t *testing.T) {
	paths := openAPIDoc(t)["paths"].(map[string]any)
	op := paths["/session/{id}/exec/{exec_id}"].(map[string]any)["get"].(map[string]any)
	if got := len(op["parameters"].([]any)); got != 2 {
		t.Errorf("parameters = %d, want 2", got)
	}
}

func loadDump(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile("schemas.dump.json")
	if err != nil {
		t.Fatal(err)
	}
	var dump map[string]json.RawMessage
	if err := json.Unmarshal(raw, &dump); err != nil {
		t.Fatal(err)
	}
	return dump
}

func TestOpenAPISchemasCoverTheDump(t *testing.T) {
	schemas := openAPIDoc(t)["components"].(map[string]any)["schemas"].(map[string]any)
	for name := range loadDump(t) {
		if _, ok := schemas[name]; !ok {
			t.Errorf("schema %q missing from the document", name)
		}
	}
}
