package nucleus

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoginUsesProjectScopedJSONContract(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/projects/project-1/auth/login" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["email"] != "user@example.test" || body["password"] != "password" {
			t.Fatalf("login body = %#v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"access-1","refresh_token":"refresh-1","access_expires_at":"2026-12-11T12:00:00Z","refresh_expires_at":"2026-12-12T12:00:00Z","token_type":"Bearer"}`))
	}))
	defer server.Close()

	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := client.Login(context.Background(), "user@example.test", "password")
	if err != nil {
		t.Fatal(err)
	}
	if credentials.AccessToken != "access-1" || credentials.RefreshToken != "refresh-1" {
		t.Fatalf("credentials = %+v", credentials)
	}
}

func TestNewClientRejectsRemoteHTTP(t *testing.T) {
	if _, err := NewClient("http://example.test", "project-1"); err == nil {
		t.Fatal("NewClient accepted cleartext remote origin")
	}
}

func TestRefreshNeverRetriesAmbiguousMutation(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = client.Refresh(context.Background(), "refresh-1")
	if calls != 1 {
		t.Fatalf("refresh requests = %d, want exactly one", calls)
	}
}

func TestRefreshReturnsRotatedCredentialsWithoutStoringThem(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/projects/project-1/auth/refresh" {
			t.Fatalf("refresh path = %q", r.URL.Path)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["refresh_token"] != "old-refresh" {
			t.Fatalf("refresh body = %#v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"new-access","refresh_token":"new-refresh","access_expires_at":"2026-12-11T12:00:00Z","refresh_expires_at":"2026-12-12T12:00:00Z","token_type":"Bearer"}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.Refresh(context.Background(), "old-refresh")
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "new-access" || got.RefreshToken != "new-refresh" {
		t.Fatalf("rotated credentials = %+v", got)
	}
}

func TestRefreshSingleFlightSharesConcurrentRotation(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"new-access","refresh_token":"new-refresh","access_expires_at":"2026-12-11T12:00:00Z","refresh_expires_at":"2026-12-12T12:00:00Z","token_type":"Bearer"}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	const callers = 12
	results := make(chan Credentials, callers)
	errors := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			credentials, err := client.RefreshSingleFlight(context.Background(), "old-refresh")
			results <- credentials
			errors <- err
		}()
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("refresh request did not start")
	}
	deadline := time.Now().Add(time.Second)
	for calls.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()
	close(results)
	close(errors)
	if calls.Load() != 1 {
		t.Fatalf("refresh calls=%d, want one", calls.Load())
	}
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	for got := range results {
		if got.AccessToken != "new-access" || got.RefreshToken != "new-refresh" {
			t.Fatalf("credentials=%+v", got)
		}
	}
}

func TestRefreshSingleFlightWaiterCanCancel(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"new-access","refresh_token":"new-refresh","access_expires_at":"2026-12-11T12:00:00Z","refresh_expires_at":"2026-12-12T12:00:00Z","token_type":"Bearer"}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	leader := make(chan error, 1)
	go func() {
		_, err := client.RefreshSingleFlight(context.Background(), "old-refresh")
		leader <- err
	}()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.RefreshSingleFlight(ctx, "old-refresh"); err == nil {
		t.Fatal("canceled waiter returned success")
	}
	close(release)
	if err := <-leader; err != nil {
		t.Fatal(err)
	}
}

func TestRefreshSingleFlightReturnsLimiterResponseWithoutRetry(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.RefreshSingleFlight(context.Background(), "old-refresh")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("error = %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("refresh calls=%d, want one", calls.Load())
	}
}

func TestAuthenticatedMethodsUseOnlyExplicitBearer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer supplied-access" {
			t.Fatalf("authorization = %q", got)
		}
		if r.URL.Path == "/v1/projects/project-1/auth/me" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"principal_id":"user-1","principal_type":"user","project_id":"project-1","role_ids":["owner"]}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	identity, err := client.Me(context.Background(), "supplied-access")
	if err != nil || identity.PrincipalID != "user-1" || identity.ProjectID != "project-1" || identity.PrincipalType != "user" {
		t.Fatalf("Me() = %+v, %v", identity, err)
	}
	if err := client.Logout(context.Background(), "supplied-access"); err != nil {
		t.Fatal(err)
	}
}

func TestAuthenticatedMethodRejectsMalformedBearerBeforeRequest(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Me(context.Background(), "token\r\nInjected: yes"); err == nil {
		t.Fatal("malformed bearer was accepted")
	}
	if calls != 0 {
		t.Fatalf("malformed bearer sent %d requests", calls)
	}
}
