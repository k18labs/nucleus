package core

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// This optional consumer test runs the compiled SDK against the same SQLite
// services and handlers used by nucleus serve.
func TestTypeScriptSDKConsumers(t *testing.T) {
	if os.Getenv("NUCLEUS_SDK_LIVE_TEST") != "1" {
		t.Skip("run npm run test:sdk-live")
	}
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	origin := "http://" + server.Listener.Addr().String()
	f := newRESTFixtureAt(t, discardLogger(), time.Now, origin)
	f.exec(`UPDATE projects SET created_at='2026-01-01T00:00:00Z'`)
	f.grant()
	f.exec(`UPDATE roles SET permissions_json='["collection.create","collection.read","record.read","record.write","record.delete","secret.manage"]' WHERE project_id='alpha' AND id='editor'`)
	// Beta's verified reader has no role. Signing out is a user session operation.
	f.exec(`INSERT INTO users(project_id,id,email_normalized,password_hash,verified_at,status,created_at)
		SELECT 'beta',id,email_normalized,password_hash,verified_at,status,created_at FROM users WHERE project_id='alpha' AND id='reader'`)
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", f.app.server.Handler)
	gateSDKRotation(t, mux, f)
	// The isolated browser fixture imports the compiled public ES modules
	// directly from the same origin, with the installed runtime dependency.
	mux.HandleFunc("GET /sdk-test/index", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(`<!doctype html><script type="importmap">{"imports":{"lossless-json":"/sdk-test/lossless/index.js"}}</script>`))
	})
	mux.Handle("/sdk-test/dist/", http.StripPrefix("/sdk-test/dist/", http.FileServer(http.Dir(filepath.Join(root, "sdk", "typescript", "dist")))))
	mux.Handle("/sdk-test/lossless/", http.StripPrefix("/sdk-test/lossless/", http.FileServer(http.Dir(filepath.Join(root, "node_modules", "lossless-json", "lib", "esm")))))
	server.Config.Handler = mux
	server.Start()
	cmd := exec.CommandContext(t.Context(), "node", "sdk/typescript/test/live.mjs")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "NUCLEUS_SDK_TEST_ORIGIN="+origin)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
}
