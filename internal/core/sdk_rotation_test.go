package core

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Timing controls exist only on the temporary loopback listener for the SDK
// integration test. Hold the actual Set-Cookie headers after SQLite commits
// rotation, so two Chromium tabs see the same in-flight state deterministically.
func gateSDKRotation(t *testing.T, mux *http.ServeMux, f *restFixture) {
	t.Helper()
	committed, release := make(chan struct{}), make(chan struct{})
	var once, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	mux.HandleFunc("POST /sdk-test/expire/{id}", func(w http.ResponseWriter, r *http.Request) {
		result, err := f.app.db.ExecContext(r.Context(), `UPDATE sessions SET access_expires_at='2001-01-01T00:00:00.000000000Z' WHERE id=? AND project_id='alpha' AND principal_type='user' AND revoked_at IS NULL`, r.PathValue("id"))
		if err != nil {
			http.Error(w, "could not expire fixture session", 500)
			return
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			http.Error(w, "missing fixture session", 404)
			return
		}
		w.WriteHeader(204)
	})
	mux.HandleFunc("GET /sdk-test/rotation-committed", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-committed:
			w.WriteHeader(204)
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("POST /sdk-test/release-rotation", func(w http.ResponseWriter, r *http.Request) { unblock(); w.WriteHeader(204) })
	mux.HandleFunc("POST /v1/projects/alpha/auth/browser/session/refresh", func(w http.ResponseWriter, r *http.Request) {
		capture := httptest.NewRecorder()
		f.app.server.Handler.ServeHTTP(capture, r)
		if capture.Code == http.StatusOK {
			once.Do(func() { close(committed) })
			select {
			case <-release:
			case <-r.Context().Done():
				return
			case <-time.After(15 * time.Second):
				http.Error(w, "fixture rotation timed out", 500)
				return
			}
		}
		for key, values := range capture.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(capture.Code)
		fmt.Fprint(w, capture.Body.String())
	})
}
