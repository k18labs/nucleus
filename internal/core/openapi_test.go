package core

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

// Read the checked-in contract and validate actual response documents from
// the SQLite-backed HTTP fixture, including every success response.
type contractSchema struct {
	Ref string `yaml:"$ref"`
}

type contractResponse struct {
	Ref     string `yaml:"$ref"`
	Content map[string]struct{ Schema contractSchema }
}

type contractParameter struct {
	Ref      string `yaml:"$ref"`
	Name     string
	In       string
	Required bool
	Schema   struct {
		ContentSchema contractSchema `yaml:"contentSchema"`
	}
}

type contractOperation struct {
	Parameters  []contractParameter
	Security    []map[string][]string
	Responses   map[string]contractResponse
	RequestBody contractResponse `yaml:"requestBody"`
}

type contract struct {
	compiler   *jsonschema.Compiler
	OpenAPI    string
	Paths      map[string]map[string]contractOperation
	Components struct {
		Responses  map[string]contractResponse
		Parameters map[string]contractParameter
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
	var document map[string]any
	if err := yaml.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	c.compiler = jsonschema.NewCompiler()
	c.compiler.AssertFormat()
	c.compiler.RegisterFormat(&jsonschema.Format{Name: "nucleus-filter-string", Validate: func(v any) error {
		if s, ok := v.(string); ok && len(s) > 1024 {
			return errors.New("filter string exceeds 1024 UTF-8 bytes")
		}
		return nil
	}})
	if err := c.compiler.AddResource("urn:nucleus:openapi", document); err != nil {
		t.Fatal(err)
	}
	return &c
}

func (c *contract) schema(t *testing.T, ref contractSchema) *jsonschema.Schema {
	t.Helper()
	if ref.Ref == "" {
		t.Fatal("expected a schema reference")
	}
	s, err := c.compiler.Compile("urn:nucleus:openapi" + ref.Ref)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (c *contract) check(t *testing.T, ref contractSchema, value any) {
	t.Helper()
	if err := c.schema(t, ref).Validate(value); err != nil {
		t.Fatal(err)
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
	enableStorageForREST(f)
	f.grant()
	base := "/v1/projects/{project_id}"
	cols := base + "/collections"
	records := cols + "/{id}/records"
	record := records + "/{record_id}"
	var collectionID, recordID, bucketID, objectID, refreshToken string
	checked := map[string]bool{}
	call := func(method, template, body string, headers map[string]string, want int) map[string]any {
		t.Helper()
		path := strings.NewReplacer("{project_id}", "alpha", "{id}", collectionID, "{record_id}", recordID, "{bucket_id}", bucketID, "{object_id}", objectID).Replace(template)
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
	call("POST", base+"/realtime/tickets", "", nil, 401)
	creds := call("POST", base+"/auth/login", loginBody, nil, 200)
	refreshToken = creds["refresh_token"].(string)
	creds = call("POST", base+"/auth/refresh", `{"refresh_token":"`+refreshToken+`"}`, nil, 200)
	f.token = creds["access_token"].(string)
	call("POST", base+"/realtime/tickets", `{"unexpected":true}`, nil, 400)
	call("POST", base+"/realtime/tickets", "", nil, 201)
	call("GET", base+"/auth/me", "", nil, 200)
	collectionID = call("POST", cols, `{"name":"docs","schema":{"fields":{}}}`, nil, 201)["id"].(string)
	call("GET", cols, "", nil, 200)
	recordID = call("POST", records, `{"data":{}}`, nil, 201)["id"].(string)
	call("GET", records, "", nil, 200)
	call("GET", record, "", nil, 200)
	call("PATCH", record, `{"data":{}}`, map[string]string{"If-Match": `"1"`}, 200)
	call("DELETE", record, "", map[string]string{"If-Match": `"2"`}, 204)
	bucketID = call("POST", base+"/buckets", `{"name":"contract-storage"}`, nil, 201)["id"].(string)
	call("GET", base+"/buckets", "", nil, 200)
	uploadPath := strings.NewReplacer("{project_id}", "alpha", "{bucket_id}", bucketID).Replace(base + "/buckets/{bucket_id}/uploads")
	uploadReq := httptest.NewRequest("POST", uploadPath, strings.NewReader("openapi"))
	uploadReq.Header.Set("Authorization", "Bearer "+f.token)
	uploadReq.Header.Set("X-Upload-Size", "7")
	uploadReq.Header.Set("Content-Type", "text/html")
	uploadResponse := httptest.NewRecorder()
	f.app.server.Handler.ServeHTTP(uploadResponse, uploadReq)
	if uploadResponse.Code != 201 {
		t.Fatalf("storage upload returned %d: %s", uploadResponse.Code, uploadResponse.Body.String())
	}
	uploadTemplate := base + "/buckets/{bucket_id}/uploads"
	c.assertResponse(t, "POST", uploadTemplate, uploadResponse)
	checked["POST "+uploadTemplate] = true
	var created map[string]any
	if err := json.Unmarshal(uploadResponse.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	objectID = created["id"].(string)
	call("GET", base+"/buckets/{bucket_id}/objects", "", nil, 200)
	call("GET", base+"/buckets/{bucket_id}/objects/{object_id}", "", nil, 200)
	issued := call("POST", base+"/buckets/{bucket_id}/objects/{object_id}/download-url", "", nil, 201)
	signedURL := issued["url"].(string)
	signedAt := strings.Index(signedURL, "/v1/")
	if signedAt < 0 {
		t.Fatalf("invalid signed URL %q", signedURL)
	}
	signedTemplate := base + "/storage/signed/{token}"
	signedPath := strings.NewReplacer("{project_id}", "alpha", "{token}", signedURL[signedAt+len("/v1/projects/alpha/storage/signed/"):]).Replace(signedTemplate)
	signedResponse := httptest.NewRecorder()
	f.app.server.Handler.ServeHTTP(signedResponse, httptest.NewRequest("GET", signedPath, nil))
	if signedResponse.Code != 200 {
		t.Fatalf("signed download returned %d", signedResponse.Code)
	}
	c.assertResponse(t, "GET", signedTemplate, signedResponse)
	checked["GET "+signedTemplate] = true
	call("DELETE", base+"/buckets/{bucket_id}/objects/{object_id}", "", nil, 204)
	policyTemplate := base + "/buckets/{bucket_id}/policies"
	policySet := call("GET", policyTemplate, "", nil, 200)
	f.exec("UPDATE sessions SET password_verified_at=NULL WHERE project_id='alpha' AND principal_id='reader' AND revoked_at IS NULL")
	replaceBody := `{"expected_version":` + strconv.FormatInt(int64(policySet["version"].(float64)), 10) + `,"rules":[]}`
	call("PUT", policyTemplate, replaceBody, nil, 403)
	call("POST", base+"/auth/step-up", `{"password":"a long test password"}`, nil, 204)
	call("PUT", policyTemplate, replaceBody, nil, 200)
	call("POST", base+"/auth/logout", "", nil, 204)
	exerciseAdminContracts(t, c, checked)
	for path, ops := range c.Paths {
		for method, op := range ops {
			if method == "parameters" {
				continue
			}
			public := strings.HasPrefix(path, "/health/") || strings.HasSuffix(path, "/login") || strings.HasSuffix(path, "/auth/refresh") || path == "/v1/auth/operator/refresh" || strings.HasSuffix(path, "/invitations/complete") || path == "/v1/auth/browser/csrf" || strings.HasSuffix(path, "/storage/signed/{token}")
			if !public && len(op.Security) == 0 {
				t.Errorf("%s %s lacks an authentication scheme", method, path)
			}
			if method != "parameters" && !checked[strings.ToUpper(method)+" "+path] {
				t.Errorf("undemonstrated operation %s %s", method, path)
			}
		}
	}
}

func TestOpenAPIFilterOperandsMatchHandler(t *testing.T) {
	c := loadContract(t)
	schema := c.schema(t, c.Components.Parameters["Filter"].Schema.ContentSchema)
	f := newRESTFixture(t)
	f.login()
	f.grant()
	col := f.call("POST", projectPath+"/collections", `{"name":"notes","schema":{"fields":{"n":{"type":"integer"},"text":{"type":"string"},"active":{"type":"boolean"}}}}`, nil, 201, "")
	path := projectPath + "/collections/" + col["id"].(string) + "/records"
	for _, tc := range []struct {
		name, raw string
		valid     bool
	}{
		{"constant", `{"op":"false"}`, true},
		{"signed minimum", `{"op":"eq","field":"record.n","value":{"kind":"integer","integer":-9223372036854775808}}`, true},
		{"signed maximum", `{"op":"eq","field":"record.n","value":{"kind":"integer","integer":9223372036854775807}}`, true},
		{"below signed minimum", `{"op":"eq","field":"record.n","value":{"kind":"integer","integer":-9223372036854775809}}`, false},
		{"above signed maximum", `{"op":"eq","field":"record.n","value":{"kind":"integer","integer":9223372036854775808}}`, false},
		{"multibyte boundary", `{"op":"eq","field":"record.text","value":{"kind":"string","string":"` + strings.Repeat("é", 512) + `"}}`, true},
		{"over multibyte boundary", `{"op":"eq","field":"record.text","value":{"kind":"string","string":"` + strings.Repeat("é", 512) + `a"}}`, false},
		{"long string", `{"op":"eq","field":"record.text","value":{"kind":"string","string":"` + strings.Repeat("a", 1025) + `"}}`, false},
		{"logical", `{"op":"and","children":[{"op":"not","children":[{"op":"false"}]},{"op":"or","children":[{"op":"true"}]}]}`, true},
		{"literal", `{"op":"gt","field":"record.n","value":{"kind":"integer","integer":0}}`, true},
		{"field comparison", `{"op":"neq","field":"record.n","compare_field":"record.n"}`, true},
		{"membership", `{"op":"in","field":"record.n","values":[{"kind":"integer","integer":7}]}`, true},
		{"constant operand", `{"op":"true","field":"record.n"}`, false},
		{"empty logical", `{"op":"or","children":[]}`, false},
		{"missing children", `{"op":"and"}`, false},
		{"not arity", `{"op":"not","children":[{"op":"true"},{"op":"true"}]}`, false},
		{"missing left", `{"op":"eq","value":{"kind":"integer","integer":1}}`, false},
		{"missing right", `{"op":"eq","field":"record.n"}`, false},
		{"two right operands", `{"op":"eq","field":"record.n","value":{"kind":"integer","integer":7},"compare_field":"record.n"}`, false},
		{"invalid scalar", `{"op":"eq","field":"record.n","value":{"kind":"boolean","integer":1}}`, false},
		{"ordered boolean", `{"op":"lt","field":"record.n","value":{"kind":"boolean","boolean":true}}`, false},
		{"string membership", `{"op":"in","field":"record.text","values":[{"kind":"string","string":"a"},{"kind":"string","string":"b"}]}`, true},
		{"boolean membership", `{"op":"in","field":"record.active","values":[{"kind":"boolean","boolean":false},{"kind":"boolean","boolean":true}]}`, true},
		{"mixed membership", `{"op":"in","field":"record.n","values":[{"kind":"integer","integer":7},{"kind":"string","string":"7"}]}`, false},
		{"empty set", `{"op":"in","field":"record.n","values":[]}`, false},
		{"oversized set", `{"op":"in","field":"record.n","values":[` + strings.Repeat(`{"kind":"integer","integer":1},`, 32) + `{"kind":"integer","integer":1}]}`, false},
		{"principal field", `{"op":"eq","field":"record.n","compare_field":"principal.id"}`, false},
		{"unsupported operator", `{"op":"regexp","field":"record.n"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var value any
			decoder := json.NewDecoder(strings.NewReader(tc.raw))
			decoder.UseNumber()
			if err := decoder.Decode(&value); err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(value); (err == nil) != tc.valid {
				t.Fatalf("OpenAPI valid=%t, want %t: %v", err == nil, tc.valid, err)
			}
			want, code := 200, ""
			if !tc.valid {
				want, code = 400, "INVALID_ARGUMENT"
			}
			f.call("GET", path+"?filter="+base64.RawURLEncoding.EncodeToString([]byte(tc.raw)), "", nil, want, code)
		})
	}
}

func TestOpenAPIBrowserMutationCredentialsAndHeaders(t *testing.T) {
	c := loadContract(t)
	const base = "/v1/projects/{project_id}"
	type operation struct{ method, path string }
	shared := []operation{
		{"post", base + "/realtime/tickets"},
		{"post", "/v1/projects"}, {"post", base + "/adopt-starter"}, {"post", base + "/invitations"},
		{"post", base + "/users/{user_id}/disable"}, {"post", base + "/sessions/{session_id}/revoke"},
		{"post", base + "/memberships/grant"}, {"post", base + "/memberships/revoke"},
		{"put", base + "/collections/{id}/policies/{action}"}, {"post", base + "/collections/{id}/policies/{action}/preview"},
		{"post", base + "/collections"}, {"post", base + "/collections/{id}/records"},
		{"patch", base + "/collections/{id}/records/{record_id}"}, {"delete", base + "/collections/{id}/records/{record_id}"},
	}
	check := func(id operation, bearer, login bool) {
		t.Helper()
		op := c.Paths[id.path][id.method]
		hasBearer, hasCookies, hasPreauth := false, false, false
		for _, scheme := range op.Security {
			_, b := scheme["bearerAuth"]
			_, a := scheme["browserAccess"]
			_, r := scheme["browserRefresh"]
			_, l := scheme["browserLogin"]
			switch {
			case b && len(scheme) == 1:
				hasBearer = true
			case a && r && len(scheme) == 2:
				hasCookies = true
			case login && l && len(scheme) == 1:
				hasPreauth = true
			default:
				t.Fatalf("%s %s declared incomplete credential group %v", id.method, id.path, scheme)
			}
		}
		if hasBearer != bearer || !hasCookies || hasPreauth != login {
			t.Fatalf("missing security alternative on %v", id)
		}
		headers := map[string]bool{}
		for _, p := range op.Parameters {
			if p.Ref != "" {
				p = c.Components.Parameters[strings.TrimPrefix(p.Ref, "#/components/parameters/")]
			}
			if p.In == "header" {
				headers[p.Name] = p.Required
			}
		}
		for _, name := range []string{"Origin", "X-Nucleus-CSRF"} {
			required, ok := headers[name]
			if !ok || required == bearer {
				t.Fatalf("%v: missing/incorrect header %s", id, name)
			}
		}
	}
	for _, id := range shared {
		check(id, true, false)
	}
	for _, root := range []string{"/v1/auth/browser/operator", base + "/auth/browser/session"} {
		login := root
		if root == "/v1/auth/browser/operator" {
			login += "/session"
		}
		check(operation{"post", login}, false, true)
		for _, suffix := range []string{"/logout", "/step-up", "/refresh"} {
			check(operation{"post", root + suffix}, false, false)
		}
	}
}
