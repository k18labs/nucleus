package nucleus

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestSecretReadsAndStepUpGatedMutations(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("authorization=%q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/projects/p/secrets" && r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"items":[],"next_cursor":null}`))
			return
		}
		if r.URL.Path == "/v1/projects/p/auth/step-up" {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["password"] != "password" || body["code"] != "123456" {
				t.Errorf("step-up body=%v", body)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1/projects/p/secrets" {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["name"] != "API_KEY" || body["value"] != "plaintext-secret" {
				t.Errorf("secret body=%v", body)
			}
			_, _ = w.Write([]byte(`{"id":"s1","project_id":"p","name":"API_KEY","active_version":1,"created_at":"now","updated_at":"now"}`))
			return
		}
		if r.Method == http.MethodPut && r.URL.Path == "/v1/projects/p/secrets/s1/versions" {
			_, _ = w.Write([]byte(`{"id":"s1","project_id":"p","name":"API_KEY","active_version":2,"created_at":"now","updated_at":"now"}`))
			return
		}
		if r.Method == http.MethodDelete && r.URL.Path == "/v1/projects/p/secrets/s1" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "p", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListSecrets(context.Background(), "token", 20, ""); err != nil {
		t.Fatal(err)
	}
	proof := StepUpProof{Password: "password", Code: "123456"}
	created, err := client.CreateSecret(context.Background(), "token", "API_KEY", "plaintext-secret", proof)
	if err != nil || created.ActiveVersion != 1 {
		t.Fatalf("CreateSecret()=%+v, %v", created, err)
	}
	if strings.Contains(strings.ToLower(mustJSON(t, created)), "plaintext-secret") {
		t.Fatal("secret value appeared in metadata")
	}
	rotated, err := client.CreateSecretVersion(context.Background(), "token", "s1", "new-secret", proof)
	if err != nil || rotated.ActiveVersion != 2 {
		t.Fatalf("CreateSecretVersion()=%+v, %v", rotated, err)
	}
	if err := client.RevokeSecret(context.Background(), "token", "s1", proof); err != nil {
		t.Fatal(err)
	}
	want := []string{"GET /v1/projects/p/secrets", "POST /v1/projects/p/auth/step-up", "POST /v1/projects/p/secrets", "POST /v1/projects/p/auth/step-up", "PUT /v1/projects/p/secrets/s1/versions", "POST /v1/projects/p/auth/step-up", "DELETE /v1/projects/p/secrets/s1"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls=%v", calls)
	}
}

func TestSecretMutationsValidateBeforeNetwork(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("invalid secret mutation reached server") }))
	defer server.Close()
	client, err := NewClient(server.URL, "p", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	proof := StepUpProof{Password: "password"}
	if _, err := client.CreateSecret(context.Background(), "token", "../bad", "x", proof); err == nil {
		t.Fatal("accepted invalid name")
	}
	if _, err := client.CreateSecret(context.Background(), "token", "OK", strings.Repeat("x", maxSecretValueBytes+1), proof); err == nil {
		t.Fatal("accepted oversized secret")
	}
	if _, err := client.CreateSecret(context.Background(), "token", "OK", "x", StepUpProof{}); err == nil {
		t.Fatal("accepted missing step-up")
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}
