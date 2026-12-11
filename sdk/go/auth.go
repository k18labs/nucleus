package nucleus

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
)

// Credentials is the OpenAPI-generated auth credential response.
type Credentials = AuthCredentials

// Login authenticates a verified project user. Credentials are returned to
// the caller and are not stored by the client.
func (c *Client) Login(ctx context.Context, email, password string) (Credentials, error) {
	var credentials Credentials
	err := c.do(ctx, http.MethodPost, "/auth/login", "", struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}{Email: email, Password: password}, &credentials)
	return credentials, err
}

// Refresh rotates a project refresh credential. It sends exactly one request;
// after an ambiguous network failure the caller must reauthenticate or inspect
// application state rather than replaying the consumed credential.
func (c *Client) Refresh(ctx context.Context, refreshToken string) (Credentials, error) {
	var credentials Credentials
	err := c.do(ctx, http.MethodPost, "/auth/refresh", "", struct {
		RefreshToken string `json:"refresh_token"`
	}{RefreshToken: refreshToken}, &credentials)
	return credentials, err
}

// RefreshSingleFlight shares one in-flight token rotation among concurrent
// calls on this Client that present the same refresh token. It does not retain
// credentials after the rotation completes, store credentials, or retry an
// ambiguous request. A 429 response is returned unchanged; the server applies
// its refresh limiter before consuming the token. Callers must still atomically
// replace their own token pair with successful returned Credentials.
func (c *Client) RefreshSingleFlight(ctx context.Context, refreshToken string) (Credentials, error) {
	if err := ctx.Err(); err != nil {
		return Credentials{}, err
	}
	if refreshToken == "" {
		return Credentials{}, errors.New("nucleus: refresh token is required")
	}
	tokenKey := sha256.Sum256([]byte(refreshToken))
	c.refreshMu.Lock()
	if c.refreshCalls == nil {
		c.refreshCalls = make(map[[32]byte]*refreshCall)
	}
	if call := c.refreshCalls[tokenKey]; call != nil {
		c.refreshMu.Unlock()
		select {
		case <-ctx.Done():
			return Credentials{}, ctx.Err()
		case <-call.done:
			return call.credentials, call.err
		}
	}
	call := &refreshCall{done: make(chan struct{})}
	c.refreshCalls[tokenKey] = call
	c.refreshMu.Unlock()

	// A caller leaving must not cancel the shared rotation for other callers.
	// Keep the request bounded by the normal SDK timeout.
	call.credentials, call.err = c.Refresh(context.Background(), refreshToken)
	c.refreshMu.Lock()
	close(call.done)
	delete(c.refreshCalls, tokenKey)
	c.refreshMu.Unlock()
	return call.credentials, call.err
}

// Logout revokes the session belonging to accessToken.
func (c *Client) Logout(ctx context.Context, accessToken string) error {
	return c.do(ctx, http.MethodPost, "/auth/logout", accessToken, nil, nil)
}

// Me reads the identity associated with accessToken.
func (c *Client) Me(ctx context.Context, accessToken string) (Identity, error) {
	var identity Identity
	err := c.do(ctx, http.MethodGet, "/auth/me", accessToken, nil, &identity)
	return identity, err
}
