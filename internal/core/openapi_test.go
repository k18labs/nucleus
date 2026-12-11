package core

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/operator_mfa"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/secrets"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"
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

func seedContractOperator(t *testing.T, f *restFixture) {
	t.Helper()
	manager, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := manager.Hash(t.Context(), "a long test password")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO operators(id,normalized_email,password_hash,status,created_at,platform_role) VALUES('contract-operator','contract-operator@example.test',?,'active','2026-12-10T00:00:00Z','operator')`, hash)
}

func grpcEnrollContractOperator(t *testing.T, f *restFixture) (string, string) {
	t.Helper()
	conn := grpcClient(t, f)
	client := v1.NewAuthServiceClient(conn)
	ctx := t.Context()
	basic := base64.StdEncoding.EncodeToString([]byte("contract-operator@example.test:a long test password"))
	challenge, err := client.OperatorLogin(metadata.AppendToOutgoingContext(ctx, "authorization", "Basic "+basic), &emptypb.Empty{})
	requireCode(t, err, 0)
	provision, err := client.BeginOperatorEnrollment(ctx, &v1.OperatorChallenge{ChallengeToken: challenge.LoginChallenge})
	requireCode(t, err, 0)
	parsed, err := url.Parse(provision.ProvisioningUri)
	if err != nil {
		t.Fatal(err)
	}
	secret := parsed.Query().Get("secret")
	code, err := totp.GenerateCodeCustom(secret, time.Now().UTC(), totp.ValidateOpts{Period: 30, Skew: 1, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := client.CompleteOperatorEnrollment(ctx, &v1.OperatorEnrollmentConfirmation{ChallengeToken: challenge.LoginChallenge, Code: code})
	requireCode(t, err, 0)
	return credentials.AccessToken, secret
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

func contractMFAHeaders(f *restFixture) map[string]string {
	keyring, err := secrets.LoadKeyring(f.cfg.Security.KeyFile)
	if err != nil {
		f.t.Fatal(err)
	}
	f.app.api.SetOperatorMFA(operator_mfa.NewService(keyring, nil))
	return nil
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
	seedContractOperator(t, f)
	keyring, err := secrets.LoadKeyring(f.cfg.Security.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	f.app.api.SetOperatorMFA(operator_mfa.NewService(keyring, nil))
	operatorLogin := f.call("POST", "/v1/auth/operator/login", `{"email":"contract-operator@example.test","password":"a long test password"}`, nil, 200, "")
	c.check(t, contractSchema{Ref: "#/components/schemas/OperatorLoginResult"}, operatorLogin)
	operatorChallenge := operatorLogin["challenge_token"].(string)
	if err := c.schema(t, contractSchema{Ref: "#/components/schemas/OperatorLoginResult"}).Validate(map[string]any{
		"access_token": "access", "refresh_token": "refresh", "access_expires_at": time.Now().UTC().Format(time.RFC3339),
		"refresh_expires_at": time.Now().UTC().Format(time.RFC3339), "token_type": "Bearer",
		"challenge_token": operatorChallenge, "challenge_expires_at": time.Now().UTC().Format(time.RFC3339), "enrollment_required": false,
	}); err == nil {
		t.Fatal("operator login result schema accepted overlapping credentials and challenge fields")
	}
	operatorProvision := f.call("POST", "/v1/auth/operator/enrollment/begin", `{"challenge_token":"`+operatorChallenge+`"}`, nil, 200, "")
	operatorURI, err := url.Parse(operatorProvision["provisioning_uri"].(string))
	if err != nil {
		t.Fatal(err)
	}
	operatorSeed := operatorURI.Query().Get("secret")
	operatorCode, err := totp.GenerateCodeCustom(operatorSeed, time.Now().UTC(), totp.ValidateOpts{Period: 30, Skew: 1, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if err != nil {
		t.Fatal(err)
	}
	operatorEnrollmentBody := `{"challenge_token":"` + operatorChallenge + `","code":"` + operatorCode + `"}`
	operatorEnrollment := f.call("POST", "/v1/auth/operator/enrollment/confirm", operatorEnrollmentBody, nil, 200, "")
	if len(operatorEnrollment["recovery_codes"].([]any)) != operator_mfa.RecoveryCodeCount {
		t.Fatal("enrollment did not return recovery codes")
	}
	f.token = ""
	operatorAccess := operatorEnrollment["access_token"].(string)
	operatorMetrics := f.request("GET", "/metrics", "", map[string]string{"Authorization": "Bearer " + operatorAccess})
	if operatorMetrics.Code != 200 || !strings.HasPrefix(operatorMetrics.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("operator metrics response = %d %q", operatorMetrics.Code, operatorMetrics.Header().Get("Content-Type"))
	}
	c.assertResponse(t, "GET", "/metrics", operatorMetrics)
	recoveryCode := operatorEnrollment["recovery_codes"].([]any)[0].(string)
	recoveryResponse := f.request("POST", "/v1/auth/operator/recovery-codes/regenerate", `{"password":"a long test password","code":"`+recoveryCode+`"}`, map[string]string{"Authorization": "Bearer " + operatorAccess})
	if recoveryResponse.Code != 200 {
		t.Fatalf("recovery regen = %d %s", recoveryResponse.Code, recoveryResponse.Body.String())
	}
	c.assertResponse(t, "POST", "/v1/auth/operator/recovery-codes/regenerate", recoveryResponse)
	var recoveryResult map[string]any
	if err := json.Unmarshal(recoveryResponse.Body.Bytes(), &recoveryResult); err != nil {
		t.Fatal(err)
	}
	if len(recoveryResult["recovery_codes"].([]any)) != operator_mfa.RecoveryCodeCount {
		t.Fatal("recovery regeneration did not return ten codes")
	}
	recoveryCodes := recoveryResult["recovery_codes"].([]any)
	cookieJar := map[string]string{}
	csrfBootstrap := f.request("GET", "/v1/auth/browser/csrf", "", nil)
	var browserState struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(csrfBootstrap.Body.Bytes(), &browserState); err != nil {
		t.Fatal(err)
	}
	applyCookies := func(response *httptest.ResponseRecorder) {
		for _, cookie := range response.Result().Cookies() {
			if cookie.MaxAge < 0 {
				delete(cookieJar, cookie.Name)
			} else {
				cookieJar[cookie.Name] = cookie.Value
			}
		}
	}
	cookieHeader := func() string {
		parts := make([]string, 0, len(cookieJar))
		for name, value := range cookieJar {
			parts = append(parts, name+"="+value)
		}
		return strings.Join(parts, "; ")
	}
	applyCookies(csrfBootstrap)
	browserHeaders := func(token string) map[string]string {
		return map[string]string{"Cookie": cookieHeader(), "Origin": "http://localhost:8080", "X-Nucleus-CSRF": token}
	}
	browserLogin := f.request("POST", "/v1/auth/browser/operator/session", `{"email":"contract-operator@example.test","password":"a long test password"}`, browserHeaders(browserState.CSRF))
	if browserLogin.Code != 200 {
		t.Fatalf("browser operator challenge = %d %s", browserLogin.Code, browserLogin.Body.String())
	}
	var browserChallenge map[string]any
	if err := json.Unmarshal(browserLogin.Body.Bytes(), &browserChallenge); err != nil {
		t.Fatal(err)
	}
	c.check(t, contractSchema{Ref: "#/components/schemas/BrowserOperatorLoginResult"}, browserChallenge)
	applyCookies(browserLogin)
	browserComplete := f.request("POST", "/v1/auth/browser/operator/session/complete", `{"code":"`+recoveryCodes[0].(string)+`"}`, browserHeaders(browserState.CSRF))
	if browserComplete.Code != 200 {
		t.Fatalf("browser operator completion = %d %s", browserComplete.Code, browserComplete.Body.String())
	}
	applyCookies(browserComplete)
	var browserCredentials struct {
		CSRF      string `json:"csrf_token"`
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(browserComplete.Body.Bytes(), &browserCredentials); err != nil {
		t.Fatal(err)
	}
	browserHeadersWithSession := browserHeaders(browserCredentials.CSRF)
	browserHeadersWithSession["X-Nucleus-Session"] = browserCredentials.SessionID
	browserRecoveryResponse := f.request("POST", "/v1/auth/browser/operator/recovery-codes/regenerate", `{"password":"a long test password","code":"`+recoveryCodes[1].(string)+`"}`, browserHeadersWithSession)
	if browserRecoveryResponse.Code != 200 {
		t.Fatalf("browser recovery regen route = %d %s", browserRecoveryResponse.Code, browserRecoveryResponse.Body.String())
	}
	c.assertResponse(t, "POST", "/v1/auth/browser/operator/recovery-codes/regenerate", browserRecoveryResponse)
	enableStorageForREST(f)
	f.exec(`UPDATE roles SET permissions_json='["bucket.create","bucket.read","collection.create","collection.read","function.manage","object.create","object.delete","object.read","policy.manage","record.delete","record.read","record.write"]' WHERE project_id='alpha' AND id='editor'`)
	f.grant()
	secretService, err := secrets.NewService(dbx.New(f.app.db, dbx.SQLite), keyring)
	if err != nil {
		t.Fatal(err)
	}
	f.app.api.SetSecrets(secretService)
	f.exec(`INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES('alpha','secret-admin','secret admin','["secret.manage"]',1)`)
	f.exec(`INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES('alpha','user','reader','secret-admin','now')`)
	base := "/v1/projects/{project_id}"
	cols := base + "/collections"
	records := cols + "/{id}/records"
	record := records + "/{record_id}"
	var collectionID, recordID, bucketID, objectID, secretID, functionID, revisionID, refreshToken string
	checked := map[string]bool{}
	call := func(method, template, body string, headers map[string]string, want int) map[string]any {
		t.Helper()
		path := strings.NewReplacer("{project_id}", "alpha", "{id}", collectionID, "{record_id}", recordID, "{bucket_id}", bucketID, "{object_id}", objectID, "{secret_id}", secretID, "{function_id}", functionID).Replace(template)
		priorToken := f.token
		if headers != nil && headers["Authorization"] != "" {
			f.token = ""
		}
		w := f.request(method, path, body, headers)
		f.token = priorToken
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
	metricsDenied := f.request("GET", "/metrics", "", nil)
	if metricsDenied.Code != 401 {
		t.Fatalf("anonymous metrics request returned %d, want 401", metricsDenied.Code)
	}
	c.assertResponse(t, "GET", "/metrics", metricsDenied)
	checked["GET /metrics"] = true
	call("GET", cols, "", nil, 401)
	call("POST", base+"/realtime/tickets", "", nil, 401)
	creds := call("POST", base+"/auth/login", loginBody, nil, 200)
	refreshToken = creds["refresh_token"].(string)
	creds = call("POST", base+"/auth/refresh", `{"refresh_token":"`+refreshToken+`"}`, nil, 200)
	f.token = creds["access_token"].(string)
	call("POST", base+"/realtime/tickets", `{"unexpected":true}`, nil, 400)
	call("POST", base+"/realtime/tickets", "", nil, 201)
	call("GET", base+"/auth/me", "", nil, 200)
	call("POST", base+"/auth/step-up", `{"password":"a long test password"}`, nil, 204)
	secret := call("POST", base+"/secrets", `{"name":"api-token","value":"openapi-secret-value"}`, nil, 201)
	secretID = secret["id"].(string)
	if secret["value"] != nil || secret["ciphertext"] != nil {
		t.Fatal("secret create response exposed secret contents")
	}
	secondSecret := call("POST", base+"/secrets", `{"name":"z-api-token","value":"another-secret-value"}`, nil, 201)
	_ = secondSecret
	secretList := call("GET", base+"/secrets", "", nil, 200)
	if _, ok := secretList["next_cursor"]; !ok {
		t.Fatal("secret list response omitted required next_cursor")
	}
	call("PUT", base+"/secrets/{secret_id}/versions", `{"value":"openapi-secret-rotated"}`, nil, 200)
	f.exec("UPDATE sessions SET password_verified_at=NULL WHERE project_id='alpha' AND principal_id='reader' AND revoked_at IS NULL")
	call("DELETE", base+"/secrets/{secret_id}", "", nil, 403)
	call("POST", base+"/auth/step-up", `{"password":"a long test password"}`, nil, 204)
	call("DELETE", base+"/secrets/{secret_id}", "", nil, 204)
	call("DELETE", base+"/secrets/{secret_id}", "", nil, 404)
	functionBody := `{"name":"contract-worker","artifact":"AGFzbQEAAAA=","manifest":{"abi_version":1,"entrypoint":"handle","capabilities":[]}}`
	call("GET", base+"/functions", "", nil, 200)
	f.exec("UPDATE sessions SET password_verified_at=NULL WHERE project_id='alpha' AND principal_id='reader' AND revoked_at IS NULL")
	call("POST", base+"/functions", functionBody, nil, 403)
	call("POST", base+"/auth/step-up", `{"password":"a long test password"}`, nil, 204)
	function := call("POST", base+"/functions", functionBody, nil, 201)
	functionID = function["id"].(string)
	firstRevisionID := function["active_revision_id"].(string)
	call("GET", base+"/functions", "", nil, 200)
	call("GET", base+"/functions/{function_id}/revisions", "", nil, 200)
	revision := call("POST", base+"/functions/{function_id}/revisions", `{"artifact":"AGFzbQEAAAAAAQAA","manifest":{"abi_version":1,"entrypoint":"handle","capabilities":[]}}`, nil, 201)
	revisionID = revision["id"].(string)
	call("POST", base+"/functions/{function_id}/activate", `{"revision_id":"`+revisionID+`"}`, nil, 200)
	call("POST", base+"/functions/{function_id}/activate", `{"revision_id":"`+firstRevisionID+`"}`, nil, 200)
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
	checked["POST /v1/auth/operator/recovery-codes/regenerate"] = true
	checked["POST /v1/auth/browser/operator/recovery-codes/regenerate"] = true
	for path, ops := range c.Paths {
		for method, op := range ops {
			if method == "parameters" {
				continue
			}
			public := strings.HasPrefix(path, "/health/") || strings.HasSuffix(path, "/login") || strings.HasSuffix(path, "/auth/refresh") || path == "/v1/auth/operator/refresh" || strings.HasSuffix(path, "/invitations/complete") || strings.HasPrefix(path, "/v1/auth/operator/enrollment/") || strings.HasSuffix(path, "/auth/operator/login/complete") || path == "/v1/auth/browser/csrf" || strings.HasSuffix(path, "/storage/signed/{token}")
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
	check(operation{"post", "/v1/auth/browser/operator/recovery-codes/regenerate"}, false, false)
}
