package rest

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/gateway"
)

func TestHandlerSetsDeadlineAndBoundsChunkedBody(t *testing.T) {
	h := New(nil, nil, nil, gateway.NewCredentialLimiter(time.Now), 12, nil, "http://localhost")
	h.route("POST", "/probe", false, func(w http.ResponseWriter, r request) error {
		deadline, ok := r.Context().Deadline()
		remaining := time.Until(deadline)
		if !ok || remaining > 30*time.Second || remaining < 29*time.Second {
			t.Fatalf("request deadline remaining: %v", remaining)
		}
		w.WriteHeader(204)
		return nil
	})
	for _, tc := range []struct{ size, status int }{{12, 204}, {13, 413}} {
		req := httptest.NewRequest("POST", "/probe", io.NopCloser(strings.NewReader(strings.Repeat("x", tc.size))))
		req.ContentLength = -1
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Fatalf("%d bytes: %d", tc.size, w.Code)
		}
	}
}
