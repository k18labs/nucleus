package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
)

func isolateAWS(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY",
		"AWS_SESSION_TOKEN", "AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3",
		"AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "AWS_USE_FIPS_ENDPOINT", "AWS_USE_DUALSTACK_ENDPOINT",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE",
		"AWS_CA_BUNDLE", "AWS_MAX_ATTEMPTS", "AWS_RETRY_MODE", "AWS_DEFAULTS_MODE",
	} {
		t.Setenv(key, "")
	}
	root := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(root, "missing-config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(root, "missing-credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

func localSDK(t *testing.T, endpoint string) *Adapter {
	t.Helper()
	isolateAWS(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "task2-test-access")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "task2-test-secret")
	t.Setenv("AWS_SESSION_TOKEN", "task2-test-session")
	t.Setenv("AWS_ENDPOINT_URL_S3", "http://192.0.2.10:8950")
	cfg := testConfig()
	cfg.Endpoint, cfg.PathStyle, cfg.AllowInsecureLoopback = endpoint, true, true
	client, err := New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestNewBuildsSignedClientWithConfiguredEndpointAndPathStyle(t *testing.T) {
	saw := make(chan struct{ path, auth, session string }, 1)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		saw <- struct{ path, auth, session string }{r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Amz-Security-Token")}
		w.WriteHeader(http.StatusOK)
	}))
	defer endpoint.Close()
	client := localSDK(t, endpoint.URL)
	if _, err := client.client.HeadObject(t.Context(), &awss3.HeadObjectInput{Bucket: aws.String(testConfig().Bucket), Key: aws.String("fixture-key")}); err != nil {
		t.Fatal("configured SDK request failed")
	}
	got := <-saw
	if got.path != "/nucleus-objects/fixture-key" ||
		!strings.Contains(got.auth, "Credential=task2-test-access/") ||
		!strings.Contains(got.auth, "/us-west-2/s3/aws4_request") ||
		got.session != "task2-test-session" {
		t.Fatal("configured path, signing region, or credentials did not reach the loopback fixture")
	}
}

func TestNewIgnoresUnvalidatedDefaultSDKEndpoint(t *testing.T) {
	isolateAWS(t)
	t.Setenv("AWS_ENDPOINT_URL", "http://192.0.2.10:8950")
	t.Setenv("AWS_ENDPOINT_URL_S3", "http://192.0.2.11:8950")
	cfg := testConfig()
	cfg.Endpoint = ""
	got, err := New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer got.Close()
	options := got.client.(*awss3.Client).Options()
	if options.BaseEndpoint != nil {
		t.Fatal("SDK accepted an endpoint through ambient credentials configuration")
	}
}

func TestNewRedactsSDKConfigurationFailure(t *testing.T) {
	isolateAWS(t)
	const private = "private-missing-profile-marker"
	t.Setenv("AWS_PROFILE", private)
	adapter, err := New(t.Context(), testConfig(), nil)
	if adapter != nil || err == nil {
		t.Fatal("configuration unexpectedly loaded")
	}
	if strings.Contains(fmt.Sprintf("%+v", err), private) || errors.Unwrap(err) != nil {
		t.Fatal("configuration error exposed the original AWS diagnostic")
	}
}

func TestCredentialProviderErrorIsRedacted(t *testing.T) {
	const private = "private-credential-provider-diagnostic"
	provider := redactedCredentials{
		shutdown: context.Background(),
		CredentialsProvider: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{}, errors.New(private)
		}),
	}
	_, err := provider.Retrieve(t.Context())
	if err == nil || strings.Contains(fmt.Sprintf("%+v", err), private) || errors.Unwrap(err) != nil {
		t.Fatal("credential retrieval exposed the raw diagnostic")
	}
}

func TestClosedClientDoesNotResolveCredentials(t *testing.T) {
	isolateAWS(t)
	adapter, err := New(t.Context(), testConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = adapter.client.HeadObject(t.Context(), &awss3.HeadObjectInput{Bucket: aws.String(testConfig().Bucket), Key: aws.String("fixture-key")})
	if !errors.Is(err, os.ErrClosed) {
		t.Fatalf("closed client checked credentials before rejecting the request: %v", err)
	}
}

type injectedClient struct{ S3API }

func TestNewUsesInjectedClientWithoutLoadingCredentials(t *testing.T) {
	isolateAWS(t)
	t.Setenv("AWS_PROFILE", "missing-profile")
	fake := &injectedClient{}
	adapter, err := New(t.Context(), testConfig(), fake)
	if err != nil || adapter.client != fake {
		t.Fatalf("injected S3 client was not retained: %v", err)
	}
	if err := errors.Join(adapter.Close(), adapter.Close()); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(adapter.shutdown.Err(), context.Canceled) {
		t.Fatal("closing an injected adapter did not mark it closed")
	}
}

func TestCloseCancelsActiveSDKResponseAndRejectsLaterRequests(t *testing.T) {
	var hits atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Length", "4")
		_, _ = io.WriteString(w, "ab")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer endpoint.Close()
	client := localSDK(t, endpoint.URL)
	defer client.Close()
	object, err := client.client.GetObject(t.Context(), &awss3.GetObjectInput{Bucket: aws.String(testConfig().Bucket), Key: aws.String("fixture-key")})
	if err != nil {
		t.Fatal(err)
	}
	defer object.Body.Close()
	body := make([]byte, 2)
	if _, err := io.ReadFull(object.Body, body); err != nil || string(body) != "ab" {
		t.Fatalf("response body began closed: %q, %v", body, err)
	}
	if err := errors.Join(client.Close(), client.Close()); err != nil {
		t.Fatal(err)
	}
	if _, err := object.Body.Read(body); err == nil {
		t.Fatal("close did not cancel the active response body")
	}
	_, err = client.client.HeadObject(t.Context(), &awss3.HeadObjectInput{Bucket: aws.String(testConfig().Bucket), Key: aws.String("fixture-key")})
	if !errors.Is(err, os.ErrClosed) || hits.Load() != 1 {
		t.Fatalf("a request after Close reached the fixture or returned the wrong error: %v, hits %d", err, hits.Load())
	}
}

func TestClientAppliesRequestTimeout(t *testing.T) {
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer endpoint.Close()
	isolateAWS(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "task2-test-access")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "task2-test-secret")
	cfg := testConfig()
	cfg.Endpoint, cfg.PathStyle, cfg.AllowInsecureLoopback = endpoint.URL, true, true
	cfg.RequestTimeout = time.Second
	adapter, err := New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	_, err = adapter.client.HeadObject(t.Context(), &awss3.HeadObjectInput{Bucket: aws.String(cfg.Bucket), Key: aws.String("fixture-key")}, func(o *awss3.Options) {
		o.Retryer = aws.NopRetryer{}
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout returned %v", err)
	}
}

func TestClientDoesNotFollowRedirectsToAnotherOrigin(t *testing.T) {
	var hits atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer destination.Close()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL+"/unexpected", http.StatusTemporaryRedirect)
	}))
	defer endpoint.Close()
	client := localSDK(t, endpoint.URL)
	_, err := client.client.HeadObject(t.Context(), &awss3.HeadObjectInput{Bucket: aws.String(testConfig().Bucket), Key: aws.String("fixture-key")})
	if err == nil || hits.Load() != 0 {
		t.Fatalf("S3 request followed the server redirect: hits=%d err=%v", hits.Load(), err)
	}
}

func stalledCredentialRefresh(t *testing.T, timeout time.Duration) (*Adapter, <-chan struct{}) {
	t.Helper()
	started, stopped := make(chan struct{}, 1), make(chan struct{}, 1)
	release := make(chan struct{})
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			select {
			case stopped <- struct{}{}:
			default:
			}
		case <-release:
		}
	}))
	t.Cleanup(func() {
		close(release)
		endpoint.Close()
	})
	isolateAWS(t)
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", endpoint.URL)
	cfg := testConfig()
	cfg.RequestTimeout = timeout
	adapter, err := New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	requestCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waiter := make(chan error, 1)
	provider := adapter.client.(*awss3.Client).Options().Credentials
	go func() {
		_, err := provider.Retrieve(requestCtx)
		waiter <- err
	}()
	select {
	case <-started:
	case err := <-waiter:
		t.Fatalf("credential request exited before contacting the fixture: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("credential endpoint never received the refresh")
	}
	cancel()
	select {
	case err := <-waiter:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("credential waiter returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("credential waiter did not cancel")
	}
	return adapter, stopped
}

func TestEndpointCredentialRefreshTimesOutAfterCallerCancels(t *testing.T) {
	_, stopped := stalledCredentialRefresh(t, time.Second)
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("the detached credential HTTP request outlived the client timeout")
	}
}

func TestCloseCancelsDetachedEndpointCredentialRefresh(t *testing.T) {
	adapter, stopped := stalledCredentialRefresh(t, 30*time.Second)
	if err := adapter.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("the detached credential HTTP request outlived adapter close")
	}
}
