package api_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type schema struct {
	Ref                 string `json:"$ref"`
	Type                any
	Const               any
	Enum                []string
	Required            []string
	Properties          map[string]schema
	AllOf, OneOf, AnyOf []schema
}

type response struct {
	Ref     string `json:"$ref"`
	Content map[string]struct{ Schema schema }
}

type operation struct {
	OperationID string
	Security    []map[string][]string
	Parameters  []struct {
		Ref string `json:"$ref"`
	}
	RequestBody struct{ Required bool }
	Responses   map[string]response
}

type contract struct {
	OpenAPI    string
	Servers    []struct{ URL string }
	Security   []map[string][]string
	Paths      map[string]map[string]operation
	Components struct {
		Parameters map[string]struct {
			Name, In string
			Required bool
		}
		Schemas   map[string]schema
		Responses map[string]response
	}
}

func load(t *testing.T) contract {
	t.Helper()
	data, err := os.ReadFile("openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc contract
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// Parse the HTTP registrations without bringing up a monitor or opening a database.
func source(t *testing.T, file string) *ast.File {
	t.Helper()
	tree, err := parser.ParseFile(token.NewFileSet(), "../internal/"+file, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func TestRoutes(t *testing.T) {
	doc := load(t)
	if doc.OpenAPI != "3.1.0" || len(doc.Servers) != 1 || doc.Servers[0].URL != "/api/v2" {
		t.Fatal("unexpected OpenAPI version or API base")
	}
	if len(doc.Security) != 1 || doc.Security[0]["sessionBearer"] == nil {
		t.Fatal("protected routes must inherit bearer authentication")
	}
	registered := map[string]string{}
	ast.Inspect(source(t, "httpapi/server.go"), func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		kind, ok := call.Fun.(*ast.Ident)
		if !ok || !slices.Contains([]string{"read", "command", "public", "stream"}, kind.Name) {
			return true
		}
		literal, ok := call.Args[0].(*ast.BasicLit)
		if !ok {
			t.Fatal("expected a literal route pattern")
		}
		pattern, err := strconv.Unquote(literal.Value)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(pattern, " /api/v2/") {
			registered[pattern] = kind.Name
		}
		return true
	})
	ids := map[string]bool{}
	for path, item := range doc.Paths {
		for method, op := range item {
			route := strings.ToUpper(method) + " /api/v2" + path
			access, ok := registered[route]
			if !ok {
				t.Errorf("%s is documented but not registered", route)
				continue
			}
			delete(registered, route)
			if op.OperationID == "" || ids[op.OperationID] {
				t.Errorf("%s has missing or duplicate operationId %q", route, op.OperationID)
			}
			ids[op.OperationID] = true
			if (access == "public") != (op.Security != nil) {
				t.Errorf("%s security disagrees with %s registration", route, access)
			}
			if _, ok := op.Responses["401"]; access != "public" && !ok {
				t.Errorf("%s missing 401", route)
			}
			if op.RequestBody.Required != (method != "get") {
				t.Errorf("%s incorrect JSON body requirement", route)
			}
			_, ok200 := op.Responses["200"]
			_, ok202 := op.Responses["202"]
			if !ok200 && !ok202 {
				t.Errorf("%s missing success response", route)
			}
			required := map[string]bool{}
			for _, ref := range op.Parameters {
				p := doc.Components.Parameters[strings.TrimPrefix(ref.Ref, "#/components/parameters/")]
				if p.Required {
					required[p.In+" "+p.Name] = true
				}
			}
			versioned := method == "put" && (path == "/settings" || path == "/jobs/{id}/priority") ||
				method == "post" && (strings.HasPrefix(path, "/files/{id}/") ||
					strings.HasPrefix(path, "/results/") || strings.HasPrefix(path, "/publications/"))
			needsKey := access == "command" || route == "GET /api/v2/commands/receipt"
			if required["header Idempotency-Key"] != needsKey ||
				required["header If-Match"] != versioned ||
				required["path id"] != strings.Contains(path, "{id}") {
				t.Errorf("%s incorrect required parameters %v", route, required)
			}
		}
	}
	for route := range registered {
		t.Errorf("%s is registered but undocumented", route)
	}
}

func TestResponseEnvelopes(t *testing.T) {
	doc := load(t)
	components := doc.Components
	for name, success := range map[string]bool{"Success": true, "Failure": false} {
		base := components.Schemas[name]
		if !slices.Equal(base.Required, []string{"success", "output", "data"}) || base.Properties["success"].Const != success {
			t.Errorf("%s must include success, output and data", name)
		}
	}
	for _, item := range doc.Paths {
		for _, op := range item {
			for status, res := range op.Responses {
				if res.Ref != "" {
					res = components.Responses[strings.TrimPrefix(res.Ref, "#/components/responses/")]
				}
				if op.OperationID == "subscribeToChanges" && status == "200" {
					if res.Content["text/event-stream"].Schema.Type != "string" {
						t.Fatal("missing live event stream")
					}
					continue
				}
				body := res.Content["application/json"].Schema
				variants := body.OneOf
				if len(variants) == 0 {
					variants = []schema{body}
				}
				for _, variant := range variants {
					doc.checkEnvelope(t, op.OperationID, status, variant)
				}
			}
		}
	}
}

func (doc contract) checkEnvelope(t *testing.T, operation, status string, variant schema) {
	t.Helper()
	schemas := doc.Components.Schemas
	if variant.Ref != "" {
		variant = schemas[strings.TrimPrefix(variant.Ref, "#/components/schemas/")]
	}
	base := "Failure"
	if strings.HasPrefix(status, "2") {
		base = "Success"
	}
	if len(variant.AllOf) != 2 || variant.AllOf[0].Ref != "#/components/schemas/"+base {
		t.Errorf("%s %s lacks a %s envelope", operation, status, base)
		return
	}
	fields := variant.AllOf[1].Properties
	if base == "Success" {
		if _, ok := fields["data"]; !ok || fields["output"].Const == nil {
			t.Errorf("%s incomplete success envelope", operation)
		}
		return
	}
	for _, code := range fields["output"].Enum {
		if !slices.Contains(schemas["Failure"].Properties["output"].Enum, code) {
			t.Errorf("%s undocumented error code %q", operation, code)
		}
	}
}

func TestLocalReferences(t *testing.T) {
	data, err := os.ReadFile("openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	var visit func(any)
	visit = func(value any) {
		switch x := value.(type) {
		case map[string]any:
			for k, v := range x {
				if k == "$ref" {
					ref, ok := v.(string)
					if !ok || !strings.HasPrefix(ref, "#/components/") {
						t.Fatalf("unexpected reference %v", v)
					}
					var current any = root
					for _, name := range strings.Split(ref[2:], "/") {
						object, _ := current.(map[string]any)
						current = object[name]
					}
					if current == nil {
						t.Errorf("broken reference %s", ref)
					}
				}
				visit(v)
			}
		case []any:
			for _, item := range x {
				visit(item)
			}
		}
	}
	visit(root)
}

func (s schema) decimalString() bool {
	if s.Ref == "#/components/schemas/Bytes" || s.Type == "string" {
		return true
	}
	return slices.ContainsFunc(s.AnyOf, schema.decimalString)
}

func checkFields(t *testing.T, schemaName string, model schema, fields []*ast.Field) {
	t.Helper()
	for _, field := range fields {
		if field.Tag == nil {
			continue
		}
		tag, err := strconv.Unquote(field.Tag.Value)
		if err != nil {
			t.Fatal(err)
		}
		key, opts, _ := strings.Cut(reflect.StructTag(tag).Get("json"), ",")
		if key == "-" || key == "" || schemaName == "Page" && key == "items" {
			continue
		}
		property, ok := model.Properties[key]
		if !ok {
			t.Errorf("%s.%s missing from contract", schemaName, key)
			continue
		}
		if slices.Contains(model.Required, key) == strings.Contains(opts, "omitempty") {
			t.Errorf("%s.%s required status disagrees with Go tag", schemaName, key)
		}
		if strings.Contains(opts, "string") && !property.decimalString() {
			t.Errorf("%s.%s must be encoded as a decimal string", schemaName, key)
		}
	}
}

// Check the JSON tags on public projections. Embedded structs such as worker
// metrics are flattened on the wire. They share the parent's schema here.
func TestProjectionFields(t *testing.T) {
	schemas := load(t).Components.Schemas
	projections := map[string][]string{
		"engine/capabilities.go": {"Capabilities"},
		"media/quality.go":       {"Verification", "EncoderQuality", "QualityReport", "QualitySample"},
		"media/acceleration.go":  {"Acceleration"},
		"media/hardware.go":      {"Format", "Device", "Telemetry"},
		"media/match.go":         {"Decision"},
		"media/profile.go":       {"Profile", "Rules"},
		"remote/metrics.go":      {"Metrics"},
		"scheduler/workers.go":   {"Worker"},
		"store/catalog.go":       {"Selection"},
		"store/delete.go":        {"DeleteScope", "DeleteItem"},
		"store/details.go":       {"Result", "Details", "DetailsFacts", "Stream", "Attempt"},
		"store/health.go":        {"Root"},
		"store/query.go":         {"Page", "File", "Job", "Event", "Totals", "PreviewItem"},
		"store/settings.go":      {"Settings"},
	}
	for path, names := range projections {
		found := map[string]bool{}
		ast.Inspect(source(t, path), func(node ast.Node) bool {
			decl, ok := node.(*ast.TypeSpec)
			if !ok || !slices.Contains(names, decl.Name.Name) {
				return true
			}
			name := decl.Name.Name
			found[name] = true
			switch name {
			case "Device":
				name = "GPU"
			case "Format":
				name = "EncoderFormat"
			case "Totals":
				name = "System"
			case "Metrics":
				name = "Worker"
			}
			checkFields(t, name, schemas[name], decl.Type.(*ast.StructType).Fields.List)
			return false
		})
		for _, name := range names {
			if !found[name] {
				t.Errorf("%s missing type %s", path, name)
			}
		}
	}
}
