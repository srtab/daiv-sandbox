package api

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

var dumpGoTypes = map[string]reflect.Type{
	"BrowserStartRequest":  reflect.TypeFor[BrowserStartRequest](),
	"BrowserStartResponse": reflect.TypeFor[BrowserStartResponse](),
	"BrowserStopResponse":  reflect.TypeFor[BrowserStopResponse](),
	"EgressConfigRequest":  reflect.TypeFor[EgressConfigRequest](),
	"EgressPolicy":         reflect.TypeFor[EgressPolicy](),
	"EgressRule":           reflect.TypeFor[EgressRule](),
	"EgressSecret":         reflect.TypeFor[EgressSecret](),
	"FsDeleteRequest":      reflect.TypeFor[FsDeleteRequest](),
	"FsDeleteResponse":     reflect.TypeFor[FsDeleteResponse](),
	"FsEditRequest":        reflect.TypeFor[FsEditRequest](),
	"FsEditResponse":       reflect.TypeFor[FsEditResponse](),
	"FsEntry":              reflect.TypeFor[FsEntry](),
	"FsGlobRequest":        reflect.TypeFor[FsGlobRequest](),
	"FsGlobResponse":       reflect.TypeFor[FsGlobResponse](),
	"FsGrepMatch":          reflect.TypeFor[FsGrepMatch](),
	"FsGrepRequest":        reflect.TypeFor[FsGrepRequest](),
	"FsGrepResponse":       reflect.TypeFor[FsGrepResponse](),
	"FsLsRequest":          reflect.TypeFor[FsLsRequest](),
	"FsLsResponse":         reflect.TypeFor[FsLsResponse](),
	"FsReadRequest":        reflect.TypeFor[FsReadRequest](),
	"FsReadResponse":       reflect.TypeFor[FsReadResponse](),
	"FsWriteRequest":       reflect.TypeFor[FsWriteRequest](),
	"FsWriteResponse":      reflect.TypeFor[FsWriteResponse](),
	"RunRequest":           reflect.TypeFor[RunRequest](),
	"RunResponse":          reflect.TypeFor[RunResponse](),
	"RunResult":            reflect.TypeFor[RunResult](),
	"SandboxCapabilities":  reflect.TypeFor[Capabilities](),
	"StartSessionRequest":  reflect.TypeFor[StartSessionRequest](),
	"StartSessionResponse": reflect.TypeFor[StartSessionResponse](),
}

// Declared with exclude=True in daiv_sandbox/schemas.py, so never serialised.
var notOnWire = map[string][]string{"RunResult": {"workdir"}}

func jsonFieldNames(t reflect.Type) []string {
	var names []string
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name == "-" || name == "" {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func TestStructsMatchSchemaDump(t *testing.T) {
	raw, err := os.ReadFile("schemas.dump.json")
	if err != nil {
		t.Fatal(err)
	}
	var dump map[string]struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(raw, &dump); err != nil {
		t.Fatal(err)
	}
	for name, schema := range dump {
		t.Run(name, func(t *testing.T) {
			goType, ok := dumpGoTypes[name]
			if !ok {
				t.Fatalf("dump entry %s has no Go type", name)
			}
			for _, field := range notOnWire[name] {
				if _, ok := schema.Properties[field]; !ok {
					t.Fatalf("exception %s.%s is not in the dump any more", name, field)
				}
				delete(schema.Properties, field)
			}
			var want []string
			for prop := range schema.Properties {
				want = append(want, prop)
			}
			slices.Sort(want)
			if got := jsonFieldNames(goType); !slices.Equal(want, got) {
				t.Fatalf("fields differ for %s\ndump %v\ngo   %v", name, want, got)
			}
		})
	}
	if len(dump) != len(dumpGoTypes) {
		t.Fatalf("dump has %d entries, Go map has %d", len(dump), len(dumpGoTypes))
	}
}
