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

func TestDecodeObjectKeyRFC8187(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  string
		bad   bool
	}{
		{input: "legacy ascii/filename.txt", want: "legacy ascii/filename.txt"},
		{input: "UTF-8''r%C3%A9sum%C3%A9%2F%F0%9F%98%80%2520", want: "résumé/😀%20"},
		{input: "UTF-8''bad%ZZ", bad: true},
		{input: "UTF-8''%FF", bad: true},
		{input: "UTF-8''raw'quote", bad: true},
	} {
		got, err := decodeObjectKey(tc.input)
		if tc.bad {
			if err == nil {
				t.Errorf("decodeObjectKey(%q) = %q, want error", tc.input, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("decodeObjectKey(%q) = %q, %v; want %q", tc.input, got, err, tc.want)
		}
	}
}
