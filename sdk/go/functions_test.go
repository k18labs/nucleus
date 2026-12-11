package nucleus

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestFunctionReadsAndStepUpGatedMutations(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("authorization=%q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/projects/p/functions":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"items":[],"next_cursor":null}`))
				return
			}
			var body struct {
				Name, Artifact string
				Manifest       FunctionManifest
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.Name != "Hello" || body.Artifact != base64.StdEncoding.EncodeToString([]byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0}) || body.Manifest.ABIVersion != 1 {
				t.Fatalf("create body=%+v", body)
			}
			_, _ = w.Write([]byte(`{"id":"f1","project_id":"p","name":"Hello","active_revision_id":"r1","created_at":"now","updated_at":"now"}`))
		case "/v1/projects/p/auth/step-up":
			if r.Method != http.MethodPost {
				t.Errorf("step-up method=%s", r.Method)
			}
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["password"] != "password" {
				t.Errorf("step-up body=%v", body)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "p", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListFunctions(context.Background(), "token", 50, "cursor"); err != nil {
		t.Fatal(err)
	}
	created, err := client.CreateFunction(context.Background(), "token", "Hello", []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0}, FunctionManifest{ABIVersion: 1, Entrypoint: "run", Capabilities: make([]string, 0)}, StepUpProof{Password: "password"})
	if err != nil || created.ID != "f1" {
		t.Fatalf("CreateFunction()=%+v, %v", created, err)
	}
	if !reflect.DeepEqual(calls, []string{"GET /v1/projects/p/functions", "POST /v1/projects/p/auth/step-up", "POST /v1/projects/p/functions"}) {
		t.Fatalf("calls=%v", calls)
	}
}

func TestFunctionMutationsRejectInvalidInputsBeforeNetwork(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("invalid function mutation reached server") }))
	defer server.Close()
	client, err := NewClient(server.URL, "p", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	proof := StepUpProof{Password: "password"}
	manifest := FunctionManifest{ABIVersion: 1, Entrypoint: "run", Capabilities: make([]string, 0)}
	if _, err := client.CreateFunction(context.Background(), "token", "../bad", []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0}, manifest, proof); err == nil {
		t.Fatal("accepted invalid name")
	}
	if _, err := client.CreateFunction(context.Background(), "token", "Good", []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0}, FunctionManifest{ABIVersion: 1, Entrypoint: "run", Capabilities: []string{"network"}}, proof); err == nil {
		t.Fatal("accepted capability")
	}
	if _, err := client.CreateFunction(context.Background(), "token", "Good", []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0}, manifest, StepUpProof{}); err == nil {
		t.Fatal("accepted missing step-up proof")
	}
	if _, err := client.CreateFunction(context.Background(), "token", "Good", []byte("bad-wasm"), manifest, proof); err == nil {
		t.Fatal("accepted invalid WebAssembly header")
	}
	duplicate := json.RawMessage(`{"abi_version":1,"entrypoint":"run","entrypoint":"evil","capabilities":[]}`)
	if err := validateFunctionWrite("Good", []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0}, duplicate, proof); err == nil {
		t.Fatal("accepted duplicate manifest field")
	}
}
