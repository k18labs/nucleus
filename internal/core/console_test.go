package core

import (
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestEmbeddedConsoleRoutes(t *testing.T) {
	f := newRESTFixture(t)
	for _, path := range []string{"/console/", "/console/invite"} {
		w := httptest.NewRecorder()
		f.app.server.Handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), "<title>nucleus") {
			t.Fatalf("GET %s: want console HTML, got %d", path, w.Code)
		}
		if w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Cache-Control") != "no-cache" || !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Fatal("missing HTML security or cache policy")
		}
		for _, kind := range []string{"js", "css"} {
			pattern := regexp.MustCompile(`/console/assets/[A-Za-z0-9_-]+-[A-Za-z0-9_-]{8,}\.` + kind)
			asset := pattern.FindString(w.Body.String())
			if asset == "" {
				t.Fatalf("missing hashed %s asset", kind)
			}
			reply := f.request("GET", asset, "", nil)
			if reply.Code != 200 || reply.Body.Len() == 0 || reply.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" || reply.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("incomplete %s asset response", kind)
			}
		}
	}
	for _, path := range []string{"/console/assets/missing.js", "/console/unknown", "/console/assets/"} {
		got := f.request("GET", path, "", nil)
		if got.Code != 404 {
			t.Errorf("%s returned %d", path, got.Code)
		}
	}
}
