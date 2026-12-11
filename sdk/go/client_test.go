package nucleus

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewClientRejectsPathAndQueryOrigins(t *testing.T) {
	for _, origin := range []string{"https://example.test/base", "https://example.test/?token=x", "https://user:pass@example.test"} {
		if _, err := NewClient(origin, "project-1"); err == nil {
			t.Errorf("NewClient(%q) succeeded", origin)
		}
	}
}

func TestClientNeverFollowsRedirects(t *testing.T) {
	var redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	client, err := NewClient(source.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	err = client.RevokeSecret(context.Background(), "sensitive-token", "secret-1", StepUpProof{Password: "long enough password"})
	if err == nil || redirected.Load() != 0 {
		t.Fatalf("redirected=%d err=%v", redirected.Load(), err)
	}
}

func TestSafeReadRetriesOnceAfterTransientStatus(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"items":[],"next_cursor":null}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListCollections(context.Background(), "token", 50, ""); err != nil || calls.Load() != 2 {
		t.Fatalf("calls=%d err=%v", calls.Load(), err)
	}
}

func TestMutationsAreNeverRetried(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.CreateRecord(context.Background(), "token", "c1", nil)
	if err == nil || calls.Load() != 1 {
		t.Fatalf("calls=%d err=%v", calls.Load(), err)
	}
}

func TestRetryAfterBeyondBoundDoesNotRetry(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListCollections(context.Background(), "token", 50, "")
	if err == nil || calls.Load() != 1 {
		t.Fatalf("calls=%d err=%v", calls.Load(), err)
	}
}

type failFirstRoundTripper struct {
	calls atomic.Int32
	inner http.RoundTripper
}

func (r *failFirstRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if r.calls.Add(1) == 1 {
		return nil, errors.New("temporary transport error")
	}
	return r.inner.RoundTrip(request)
}

func TestSafeReadRetriesOnceAfterNetworkFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"items":[],"next_cursor":null}`))
	}))
	defer server.Close()
	transport := &failFirstRoundTripper{inner: http.DefaultTransport}
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback(), WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListCollections(context.Background(), "token", 50, ""); err != nil || transport.calls.Load() != 2 {
		t.Fatalf("calls=%d err=%v", transport.calls.Load(), err)
	}
}

func TestNewClientRejectsNonSegmentProjectIDs(t *testing.T) {
	for _, projectID := range []string{"../other", "alpha%2fbeta", "alpha;param", "α"} {
		if _, err := NewClient("https://example.test", projectID); err == nil {
			t.Errorf("NewClient accepted project ID %q", projectID)
		}
	}
}

func TestClientBoundsResponseBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}` + strings.Repeat(" ", maxResponseBytes)))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListCollections(context.Background(), "token", 50, ""); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized response error = %v", err)
	}
}

func TestClientHonorsRequestCancellation(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := client.ListCollections(ctx, "token", 50, "")
		result <- err
	}()
	<-started
	cancel()
	if err := <-result; err == nil {
		t.Fatal("cancelled request succeeded")
	}
}

func TestSafeReadHonorsCallerDeadlineDuringRetry(t *testing.T) {
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	_, err = client.ListCollections(ctx, "token", 50, "")
	if err == nil {
		t.Fatal("read succeeded despite caller deadline")
	}
	<-started
}

func TestClientRequestTimeoutMustBePositive(t *testing.T) {
	for _, timeout := range []time.Duration{0, -time.Second} {
		if _, err := NewClient("https://example.test", "p", WithRequestTimeout(timeout)); err == nil {
			t.Fatalf("accepted timeout %s", timeout)
		}
	}
}
