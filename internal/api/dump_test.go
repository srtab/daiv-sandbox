package api

import (
	"encoding/json"
	"maps"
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

// Today's @computed_field properties: sent on the wire, absent from the dump's validation-mode schemas.
var computedKeys = map[string][]string{"FsDeleteResponse": {"ok"}, "FsWriteResponse": {"ok"}}

var responseTypes = []string{
	"BrowserStartResponse", "BrowserStopResponse", "FsDeleteResponse", "FsEditResponse", "FsEntry", "FsGlobResponse",
	"FsGrepMatch", "FsGrepResponse", "FsLsResponse", "FsReadResponse", "FsWriteResponse", "RunResponse", "RunResult",
	"SandboxCapabilities", "StartSessionResponse",
}

func jsonFieldNames(t *testing.T, typ reflect.Type) []string {
	t.Helper()
	var names []string
	for i := range typ.NumField() {
		f := typ.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch {
		case name == "-" || !f.IsExported() && !f.Anonymous:
			continue
		case name == "":
			t.Fatalf("%s.%s has no JSON name, so its wire key is not pinned", typ.Name(), f.Name)
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func marshalledKeys(t *testing.T, typ reflect.Type) []string {
	t.Helper()
	raw, err := json.Marshal(reflect.New(typ).Elem().Interface())
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(obj))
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
			want := slices.Sorted(maps.Keys(schema.Properties))
			if got := jsonFieldNames(t, goType); !slices.Equal(want, got) {
				t.Fatalf("fields differ for %s\ndump %v\ngo   %v", name, want, got)
			}
			if !slices.Contains(responseTypes, name) {
				return
			}
			got := marshalledKeys(t, goType)
			for _, key := range computedKeys[name] {
				i := slices.Index(got, key)
				if i < 0 {
					t.Fatalf("computed key %s.%s is not marshalled any more", name, key)
				}
				got = slices.Delete(got, i, i+1)
			}
			if !slices.Equal(want, got) {
				t.Fatalf("wire keys differ for %s\ndump %v\nwire %v", name, want, got)
			}
		})
	}
	if len(dump) != len(dumpGoTypes) {
		t.Fatalf("dump has %d entries, Go map has %d", len(dump), len(dumpGoTypes))
	}
	for _, name := range slices.Concat(responseTypes, slices.Collect(maps.Keys(computedKeys))) {
		if _, ok := dump[name]; !ok {
			t.Fatalf("%s is listed as a response type but is not in the dump", name)
		}
	}
}
