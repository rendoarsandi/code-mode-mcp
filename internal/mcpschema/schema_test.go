package mcpschema

import (
	"reflect"
	"slices"
	"testing"
)

func TestBenchSchemasDeriveFromCanonicalSchemas(t *testing.T) {
	cases := []struct {
		name  string
		base  func() map[string]any
		bench func() map[string]any
	}{
		{name: "code_read", base: CodeReadInputSchema, bench: BenchCodeReadInputSchema},
		{name: "code_exec", base: CodeExecInputSchema, bench: BenchCodeExecInputSchema},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseProps := tc.base()["properties"].(map[string]any)
			benchSchema := tc.bench()
			benchProps := benchSchema["properties"].(map[string]any)

			if _, hasCwd := benchProps["cwd"]; hasCwd {
				t.Fatalf("%s bench schema must exclude cwd", tc.name)
			}
			if _, hasRunID := benchProps["runId"]; !hasRunID {
				t.Fatalf("%s bench schema must include runId", tc.name)
			}
			req, ok := benchSchema["required"].([]string)
			if !ok || !slices.Contains(req, "runId") {
				t.Fatalf("%s bench schema must require runId, got %#v", tc.name, benchSchema["required"])
			}

			for k, v := range baseProps {
				if k == "cwd" {
					continue
				}
				got, exists := benchProps[k]
				if !exists {
					t.Fatalf("%s bench schema missing property %q from canonical schema", tc.name, k)
				}
				if !reflect.DeepEqual(got, v) {
					t.Fatalf("%s bench schema property %q drifted: got %#v want %#v", tc.name, k, got, v)
				}
			}
			for k := range benchProps {
				if k == "runId" {
					continue
				}
				if _, exists := baseProps[k]; !exists {
					t.Fatalf("%s bench schema has unexpected extra property %q", tc.name, k)
				}
			}
		})
	}
}

func TestSchemaBuildersReturnFreshMaps(t *testing.T) {
	s1 := CodeExecInputSchema()
	props1 := s1["properties"].(map[string]any)
	props1["injected"] = map[string]any{"type": "string"}
	delete(props1, "vars")

	s2 := CodeExecInputSchema()
	props2 := s2["properties"].(map[string]any)
	if _, exists := props2["injected"]; exists {
		t.Fatalf("mutating one schema instance leaked into subsequent calls")
	}
	if _, exists := props2["vars"]; !exists {
		t.Fatalf("deleting property from one schema instance affected subsequent calls")
	}
}
