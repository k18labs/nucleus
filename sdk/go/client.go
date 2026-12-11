package nucleus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	ws "github.com/coder/websocket"
)

const maxResponseBytes = 1 << 20
const defaultRequestTimeout = 30 * time.Second

// Client sends requests to one nucleus project. It does not retain credentials.
type Client struct {
	origin         *url.URL
	projectID      string
	http           *http.Client
	maxUploadBytes int64
	requestTimeout time.Duration
	refreshMu      sync.Mutex
	refreshCalls   map[[32]byte]*refreshCall
}

type refreshCall struct {
	done        chan struct{}
	credentials Credentials
	err         error
}

// websocketDial is replaceable in package tests without changing the public
// transport contract.
var websocketDial = ws.Dial

// Option configures a Client.
type Option func(*clientOptions)

type clientOptions struct {
	httpClient            *http.Client
	allowInsecureLoopback bool
	maxUploadBytes        int64
	requestTimeout        time.Duration
}

// WithHTTPClient sets the HTTP client used for requests. Its timeout and
// transport are respected; request contexts remain authoritative.
func WithHTTPClient(client *http.Client) Option {
	return func(options *clientOptions) { options.httpClient = client }
}

// AllowInsecureLoopback permits HTTP only for localhost or a loopback IP. It is
// intended for local development and tests.
func AllowInsecureLoopback() Option {
	return func(options *clientOptions) { options.allowInsecureLoopback = true }
}

// WithMaxUploadBytes sets the maximum accepted object upload size. The default
// is 64 MiB, matching the console client default.
func WithMaxUploadBytes(max int64) Option {
	return func(options *clientOptions) { options.maxUploadBytes = max }
}

// WithRequestTimeout sets the maximum duration of a single SDK request.
// A shorter deadline on the call context takes precedence.
func WithRequestTimeout(timeout time.Duration) Option {
	return func(options *clientOptions) { options.requestTimeout = timeout }
}

// NewClient creates a client for a single project. Remote origins must use
// HTTPS. Userinfo, paths, query strings and fragments are not accepted.
func NewClient(origin, projectID string, options ...Option) (*Client, error) {
	if !validProjectID(projectID) {
		return nil, errors.New("nucleus: invalid project ID")
	}
	u, err := url.Parse(origin)
	if err != nil || u == nil || !u.IsAbs() || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("nucleus: origin must be an absolute HTTP(S) origin without path, credentials, query, or fragment")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, errors.New("nucleus: origin scheme must be HTTPS")
	}
	var config clientOptions
	config.maxUploadBytes = 64 << 20
	config.requestTimeout = defaultRequestTimeout
	for _, option := range options {
		if option == nil {
			return nil, errors.New("nucleus: nil client option")
		}
		option(&config)
	}
	if config.maxUploadBytes < 0 {
		return nil, errors.New("nucleus: maximum upload size cannot be negative")
	}
	if config.requestTimeout <= 0 {
		return nil, errors.New("nucleus: request timeout must be positive")
	}
	if u.Scheme != "https" && !(config.allowInsecureLoopback && isLoopbackHost(u.Hostname())) {
		return nil, errors.New("nucleus: cleartext HTTP is permitted only for explicitly enabled loopback origins")
	}
	httpClient := config.httpClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	// Never replay authenticated or secret-bearing requests through a redirect.
	// Copy the caller's client so configuring this SDK does not mutate shared state.
	safeHTTPClient := *httpClient
	safeHTTPClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	httpClient = &safeHTTPClient
	u.Path = ""
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return &Client{origin: u, projectID: projectID, http: httpClient, maxUploadBytes: config.maxUploadBytes, requestTimeout: config.requestTimeout}, nil
}

func validProjectID(projectID string) bool {
	if projectID == "" || len(projectID) > 128 {
		return false
	}
	for _, r := range projectID {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// APIError describes a non-success REST response without exposing the response
// body, which may contain sensitive server or request details.
type APIError struct {
	StatusCode int
	RequestID  string
}

func (e *APIError) Error() string {
	if e.RequestID == "" {
		return fmt.Sprintf("nucleus: HTTP request failed with status %d", e.StatusCode)
	}
	return fmt.Sprintf("nucleus: HTTP request failed with status %d (request %s)", e.StatusCode, e.RequestID)
}

func (c *Client) endpoint(path string) string {
	return c.origin.String() + "/v1/projects/" + url.PathEscape(c.projectID) + path
}

func (c *Client) do(ctx context.Context, method, path, bearer string, body any, output any) error {
	return c.doWithHeaders(ctx, method, path, bearer, nil, body, output)
}

func (c *Client) doWithHeaders(ctx context.Context, method, path, bearer string, headers map[string]string, body any, output any) error {
	requestCtx, cancel := boundedContext(ctx, c.requestTimeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("nucleus: encode request: %w", err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(requestCtx, method, c.endpoint(path), reader)
	if err != nil {
		return fmt.Errorf("nucleus: create request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		if strings.ContainsAny(bearer, "\r\n") {
			return errors.New("nucleus: invalid bearer token")
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	for attempt := 0; ; attempt++ {
		if err := requestCtx.Err(); err != nil {
			return err
		}
		do := c.http.Do
		if method == http.MethodGet {
			do = func(request *http.Request) (*http.Response, error) {
				client := *c.http
				client.Timeout = 0
				return client.Do(request)
			}
		}
		response, requestErr := do(req)
		if requestErr != nil {
			if method == http.MethodGet && attempt == 0 && requestCtx.Err() == nil {
				if err := retryRead(requestCtx, ""); err == nil {
					req = req.Clone(requestCtx)
					continue
				}
			}
			return fmt.Errorf("nucleus: request failed: %w", requestErr)
		}
		if method == http.MethodGet && attempt == 0 && (response.StatusCode == http.StatusBadGateway || response.StatusCode == http.StatusServiceUnavailable || response.StatusCode == http.StatusGatewayTimeout) {
			delay := response.Header.Get("Retry-After")
			response.Body.Close()
			if err := retryRead(requestCtx, delay); err == nil {
				req = req.Clone(requestCtx)
				continue
			}
			return &APIError{StatusCode: response.StatusCode, RequestID: response.Header.Get("X-Request-ID")}
		}
		defer response.Body.Close()
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return &APIError{StatusCode: response.StatusCode, RequestID: response.Header.Get("X-Request-ID")}
		}
		if output == nil {
			_, err := io.Copy(io.Discard, io.LimitReader(response.Body, maxResponseBytes+1))
			if err != nil {
				return fmt.Errorf("nucleus: read response: %w", err)
			}
			return nil
		}
		limited := io.LimitReader(response.Body, maxResponseBytes+1)
		data, err := io.ReadAll(limited)
		if err != nil {
			return fmt.Errorf("nucleus: read response: %w", err)
		}
		if len(data) > maxResponseBytes {
			return errors.New("nucleus: response exceeds 1048576 bytes")
		}
		if err := json.Unmarshal(data, output); err != nil {
			return fmt.Errorf("nucleus: decode response: %w", err)
		}
		return nil
	}
}

func retryRead(ctx context.Context, retryAfter string) error {
	delay := 100 * time.Millisecond
	if retryAfter != "" {
		if seconds, err := strconv.Atoi(retryAfter); err == nil {
			delay = time.Duration(seconds) * time.Second
		} else if at, err := http.ParseTime(retryAfter); err == nil {
			delay = time.Until(at)
		} else {
			return errors.New("nucleus: invalid Retry-After")
		}
	}
	if delay < 0 {
		delay = 0
	}
	if delay > time.Second {
		return errors.New("nucleus: Retry-After exceeds one second")
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func boundedContext(parent context.Context, maximum time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := parent.Deadline(); ok && time.Until(deadline) <= maximum {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, maximum)
}
