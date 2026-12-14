// Package console serves the static administration interface.
package console

import (
	"embed"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

//go:embed dist/index.html dist/assets/* licenses.txt
var content embed.FS

const csp = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; font-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-cache")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		file := "dist/index.html"
		switch r.URL.Path {
		case "/console/", "/console/invite":
		case "/console/licenses":
			file = "licenses.txt"
		default:
			name, ok := strings.CutPrefix(r.URL.Path, "/console/assets/")
			if !ok || !fs.ValidPath(name) || name == "." || strings.Contains(name, "/") {
				http.NotFound(w, r)
				return
			}
			file = "dist/assets/" + name
		}
		data, err := content.Open(file)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer data.Close()
		types := map[string]string{".txt": "text/plain; charset=utf-8", ".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8"}
		kind, ok := types[path.Ext(file)]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", kind)
		if strings.HasPrefix(file, "dist/assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		// Embedded regular files implement io.ReadSeeker. Serve without
		// allocating another copy of the bundle for each request.
		http.ServeContent(w, r, file, time.Time{}, data.(io.ReadSeeker))
	})
}
