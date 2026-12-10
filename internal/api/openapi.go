package api

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

//go:embed schemas.dump.json
var schemaDump []byte

type Route struct {
	Method, Path, Summary, Request, Response string
	Auth                                     bool
}

func fsRoute(op, summary, req, resp string) Route {
	return Route{"POST", "/session/{id}/fs/" + op, summary, req, resp, true}
}

var Routes = []Route{
	{"POST", "/session/", "Start a session", "StartSessionRequest", "StartSessionResponse", true},
	{"POST", "/session/{id}/", "Run commands in a session", "RunRequest", "RunResponse", true},
	{"GET", "/session/{id}/", "Check that a session exists", "", "", true},
	{"DELETE", "/session/{id}/", "Close a session", "", "", true},
	{"POST", "/session/{id}/seed/", "Seed a session with archives", "", "", true},
	{"PUT", "/session/{id}/egress/", "Refresh a session's egress configuration", "EgressConfigRequest", "", true},
	{"POST", "/session/{id}/exec/", "Start a background command", "", "", true},
	{"GET", "/session/{id}/exec/{exec_id}", "Read a background command", "", "", true},
	{"POST", "/session/{id}/browser/", "Start the session browser", "BrowserStartRequest", "BrowserStartResponse", true},
	{"DELETE", "/session/{id}/browser/", "Stop the session browser", "", "BrowserStopResponse", true},
	{"GET", "/session/{id}/browser/cdp", "Chrome DevTools Protocol websocket", "", "", true},
	{"GET", "/-/health/", "Health check", "", "", false},
	{"GET", "/-/version/", "Service version", "", "", false},
	{"GET", "/-/capabilities/", "Service capabilities", "", "SandboxCapabilities", false},
	fsRoute("ls", "List a directory", "FsLsRequest", "FsLsResponse"),
	fsRoute("read", "Read a file", "FsReadRequest", "FsReadResponse"),
	fsRoute("grep", "Search file contents", "FsGrepRequest", "FsGrepResponse"),
	fsRoute("glob", "Find files by pattern", "FsGlobRequest", "FsGlobResponse"),
	fsRoute("edit", "Edit a file", "FsEditRequest", "FsEditResponse"),
	fsRoute("delete", "Delete a path", "FsDeleteRequest", "FsDeleteResponse"),
	fsRoute("write", "Write a file", "FsWriteRequest", "FsWriteResponse"),
}

var pathParam = regexp.MustCompile(`\{([^}]+)\}`)

func schemaRef(name string) map[string]any {
	return map[string]any{"$ref": "#/components/schemas/" + name}
}

func rewriteRefs(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, c := range x {
			if s, ok := c.(string); ok && k == "$ref" {
				x[k] = "#/components/schemas/" + strings.TrimPrefix(s, "#/$defs/")
				continue
			}
			rewriteRefs(c)
		}
	case []any:
		for _, c := range x {
			rewriteRefs(c)
		}
	}
}

func OpenAPI(version string) ([]byte, error) {
	var dump map[string]map[string]any
	if err := json.Unmarshal(schemaDump, &dump); err != nil {
		return nil, err
	}
	schemas := map[string]any{}
	for _, schema := range dump {
		if defs, ok := schema["$defs"].(map[string]any); ok {
			for name, def := range defs {
				schemas[name] = def
			}
		}
	}
	for name, schema := range dump {
		delete(schema, "$defs")
		schemas[name] = schema
	}
	rewriteRefs(schemas)

	paths := map[string]any{}
	for _, r := range Routes {
		op := map[string]any{
			"summary":   r.Summary,
			"responses": map[string]any{"200": map[string]any{"description": "Successful Response"}},
		}
		if params := pathParam.FindAllStringSubmatch(r.Path, -1); len(params) > 0 {
			list := []any{}
			for _, m := range params {
				list = append(list, map[string]any{
					"name": m[1], "in": "path", "required": true, "schema": map[string]any{"type": "string"},
				})
			}
			op["parameters"] = list
		}
		if r.Request != "" {
			op["requestBody"] = map[string]any{
				"required": true,
				"content":  map[string]any{"application/json": map[string]any{"schema": schemaRef(r.Request)}},
			}
		}
		if r.Response != "" {
			op["responses"] = map[string]any{"200": map[string]any{
				"description": "Successful Response",
				"content":     map[string]any{"application/json": map[string]any{"schema": schemaRef(r.Response)}},
			}}
		}
		if r.Auth {
			op["security"] = []any{map[string]any{"APIKeyHeader": []any{}}}
		}
		item, _ := paths[r.Path].(map[string]any)
		if item == nil {
			item = map[string]any{}
			paths[r.Path] = item
		}
		item[strings.ToLower(r.Method)] = op
	}

	return json.Marshal(map[string]any{
		"openapi": "3.1.0",
		"info":    map[string]any{"title": "DAIV Sandbox", "version": version},
		"paths":   paths,
		"components": map[string]any{
			"schemas": schemas,
			"securitySchemes": map[string]any{
				"APIKeyHeader": map[string]any{"type": "apiKey", "in": "header", "name": "X-API-Key"},
			},
		},
	})
}

// DocRoutes serves the document and its two pages, keyed "GET /path"; they need no API key.
func DocRoutes(version string) map[string]http.HandlerFunc {
	spec, err := OpenAPI(version)
	serve := func(ctype string, body []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			if err != nil {
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", ctype)
			_, _ = w.Write(body)
		}
	}
	const html = "text/html; charset=utf-8"
	return map[string]http.HandlerFunc{
		"GET /openapi.json": serve("application/json", spec),
		"GET /docs":         serve(html, DocsHTML("openapi.json")),
		"GET /redoc":        serve(html, RedocHTML("openapi.json")),
	}
}
