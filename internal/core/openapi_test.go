package core

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// Read the checked-in contract and validate actual response documents from
// the SQLite-backed HTTP fixture, including every success response.
type contractSchema struct {
	Ref                  string `yaml:"$ref"`
	Type                 any
	Format               string
	Required             []string
	AdditionalProperties any `yaml:"additionalProperties"`
	Properties           map[string]contractSchema
	Items                *contractSchema
}

type contractResponse struct {
	Ref     string `yaml:"$ref"`
	Content map[string]struct{ Schema contractSchema }
}

type contractOperation struct {
	Responses   map[string]contractResponse
	RequestBody contractResponse `yaml:"requestBody"`
}

type contract struct {
	OpenAPI    string
	Paths      map[string]map[string]contractOperation
	Components struct {
		Responses map[string]contractResponse
		Schemas   map[string]contractSchema
	}
}

func loadContract(t *testing.T) *contract {
	t.Helper()
	raw, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var c contract
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	if c.OpenAPI != "3.1.0" {
		t.Fatal("expected OpenAPI 3.1.0")
	}
	return &c
}

func (c *contract) check(t *testing.T, s contractSchema, v any) {
	t.Helper()
	if s.Ref != "" {
		target, ok := c.Components.Schemas[strings.TrimPrefix(s.Ref, "#/components/schemas/")]
		if !ok {
			t.Fatalf("unknown schema %s", s.Ref)
		}
		c.check(t, target, v)
		return
	}
	if union, ok := s.Type.([]any); ok {
		for _, typ := range union {
			if typ == "null" && v == nil {
				return
			}
			if typ == "string" {
				if _, ok := v.(string); ok {
					return
				}
			}
		}
		t.Fatalf("invalid nullable value of type %T", v)
	}
	switch s.Type {
	case "object":
		obj, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("expected object, got %T", v)
		}
		for _, key := range s.Required {
			if _, ok := obj[key]; !ok {
				t.Fatalf("missing required property %s", key)
			}
		}
		if allowed, ok := s.AdditionalProperties.(bool); ok && !allowed {
			for key := range obj {
				if _, ok := s.Properties[key]; !ok {
					t.Fatalf("unexpected response property %q", key)
				}
			}
		}
		for key, sub := range s.Properties {
			if value, ok := obj[key]; ok {
				c.check(t, sub, value)
			}
		}
	case "array":
		a, ok := v.([]any)
		if !ok {
			t.Fatalf("expected array, got %T", v)
		}
		if s.Items != nil {
			for _, item := range a {
				c.check(t, *s.Items, item)
			}
		}
	case "string":
		value, ok := v.(string)
		if !ok {
			t.Fatalf("expected string, got %T", v)
		}
		if s.Format == "date-time" {
			if _, err := time.Parse(time.RFC3339Nano, value); err != nil {
				t.Fatal(err)
			}
		}
	case "integer":
		n, ok := v.(float64)
		if !ok || n != float64(int64(n)) {
			t.Fatalf("expected integer, got %T", v)
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			t.Fatalf("expected boolean, got %T", v)
		}
	}
}

func (c *contract) assertResponse(t *testing.T, method, path string, w *httptest.ResponseRecorder) {
	t.Helper()
	op, ok := c.Paths[path][strings.ToLower(method)]
	if !ok {
		t.Fatalf("undocumented operation %s %s", method, path)
	}
	res, ok := op.Responses[strconv.Itoa(w.Code)]
	if !ok {
		t.Fatalf("undocumented status %d on %s %s", w.Code, method, path)
	}
	if res.Ref != "" {
		res, ok = c.Components.Responses[strings.TrimPrefix(res.Ref, "#/components/responses/")]
		if !ok {
			t.Fatal("unknown response reference")
		}
	}
	if len(res.Content) == 0 {
		if w.Body.Len() != 0 {
			t.Fatal("undocumented response body")
		}
		return
	}
	media := strings.Split(w.Header().Get("Content-Type"), ";")[0]
	content, ok := res.Content[media]
	if !ok {
		t.Fatalf("undocumented media type %s", media)
	}
	if media == "application/json" {
		var value any
		if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil {
			t.Fatal(err)
		}
		c.check(t, content.Schema, value)
	}
}

func TestHealthProbesRejectUndocumentedMethods(t *testing.T) {
	f := newRESTFixture(t)
	for _, path := range []string{"/health/live", "/health/ready"} {
		for _, method := range []string{"HEAD", "POST", "DELETE", "OPTIONS"} {
			t.Run(method+path, func(t *testing.T) {
				response := f.request(method, path, "", nil)
				if response.Code != 405 || response.Header().Get("Allow") != "GET" {
					t.Fatalf("got status %d, Allow %q; want 405, GET", response.Code, response.Header().Get("Allow"))
				}
			})
		}
	}
}

func TestOpenAPIResponsesMatchServedRoutes(t *testing.T) {
	c := loadContract(t)
	f := newRESTFixture(t)
	f.grant()
	base := "/v1/projects/{project_id}"
	cols := base + "/collections"
	records := cols + "/{id}/records"
	record := records + "/{record_id}"
	var collectionID, recordID, refreshToken string
	checked := map[string]bool{}
	call := func(method, template, body string, headers map[string]string, want int) map[string]any {
		t.Helper()
		path := strings.NewReplacer("{project_id}", "alpha", "{id}", collectionID, "{record_id}", recordID).Replace(template)
		w := f.request(method, path, body, headers)
		if w.Code != want {
			t.Fatalf("%s %s returned %d want %d", method, template, w.Code, want)
		}
		if body != "" && want < 300 {
			content, ok := c.Paths[template][strings.ToLower(method)].RequestBody.Content["application/json"]
			if !ok {
				t.Fatalf("undocumented request body on %s %s", method, template)
			}
			var value any
			if err := json.Unmarshal([]byte(body), &value); err != nil {
				t.Fatal(err)
			}
			c.check(t, content.Schema, value)
		}
		c.assertResponse(t, method, template, w)
		checked[method+" "+template] = true
		var obj map[string]any
		if strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
			if err := json.Unmarshal(w.Body.Bytes(), &obj); err != nil {
				t.Fatal(err)
			}
		}
		return obj
	}
	call("GET", "/health/live", "", nil, 200)
	call("GET", "/health/ready", "", nil, 200)
	call("GET", cols, "", nil, 401)
	creds := call("POST", base+"/auth/login", loginBody, nil, 200)
	refreshToken = creds["refresh_token"].(string)
	creds = call("POST", base+"/auth/refresh", `{"refresh_token":"`+refreshToken+`"}`, nil, 200)
	f.token = creds["access_token"].(string)
	call("GET", base+"/auth/me", "", nil, 200)
	collectionID = call("POST", cols, `{"name":"docs","schema":{"fields":{}}}`, nil, 201)["id"].(string)
	call("GET", cols, "", nil, 200)
	recordID = call("POST", records, `{"data":{}}`, nil, 201)["id"].(string)
	call("GET", records, "", nil, 200)
	call("GET", record, "", nil, 200)
	call("PATCH", record, `{"data":{}}`, map[string]string{"If-Match": `"1"`}, 200)
	call("DELETE", record, "", map[string]string{"If-Match": `"2"`}, 204)
	call("POST", base+"/auth/logout", "", nil, 204)
	for path, ops := range c.Paths {
		for method := range ops {
			if method != "parameters" && !checked[strings.ToUpper(method)+" "+path] {
				t.Errorf("undemonstrated operation %s %s", method, path)
			}
		}
	}
}
