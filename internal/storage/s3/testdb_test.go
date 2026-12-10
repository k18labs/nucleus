package s3

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

// TestRustFSFixtureHealth exercises the real fixture without needing the
// object adapter or S3 credentials.
func TestRustFSFixtureHealth(t *testing.T) {
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("S3_TEST_ENDPOINT is unset; start the RustFS integration fixture")
	}
	base, err := url.Parse(endpoint)
	if err != nil || base.Scheme != "http" || base.User != nil || base.RawQuery != "" ||
		base.Fragment != "" || (base.Path != "" && base.Path != "/") ||
		!net.ParseIP(base.Hostname()).IsLoopback() {
		t.Fatal("S3_TEST_ENDPOINT must be a loopback HTTP origin without credentials")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base.JoinPath("health").String(), nil)
	if err != nil {
		t.Fatal("could not build the RustFS health request")
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal("could not reach the configured RustFS fixture")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("RustFS health status = %d; want 200", response.StatusCode)
	}
}
