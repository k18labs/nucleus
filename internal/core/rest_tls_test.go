package core

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/config"
)

func TestExternalRESTRequiresWorkingTLS(t *testing.T) {
	seed := httptest.NewTLSServer(http.NotFoundHandler())
	pair := seed.TLS.Certificates[0]
	seed.Close()
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	for _, f := range []struct {
		path, kind string
		data       []byte
	}{{certPath, "CERTIFICATE", pair.Certificate[0]}, {keyPath, "PRIVATE KEY", key}} {
		if err := os.WriteFile(f.path, pem.EncodeToMemory(&pem.Block{Type: f.kind, Bytes: f.data}), 0600); err != nil {
			t.Fatal(err)
		}
	}
	configText := func(public, cert, key string) string {
		return fmt.Sprintf("[server]\nlisten='0.0.0.0:0'\npublic_url='%s'\ntls_cert_file='%s'\ntls_key_file='%s'", public, cert, key)
	}
	for _, bad := range []string{configText("http://example.test", certPath, keyPath), configText("https://example.test", certPath, ""), configText("https://example.test", certPath, certPath)} {
		if _, err := config.Load(strings.NewReader(bad)); err == nil {
			t.Fatal("invalid external TLS config accepted")
		}
	}
	cfg, err := config.Load(strings.NewReader(configText("https://example.test", certPath, keyPath)))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database.Path = filepath.Join(dir, "tls.db")
	app, err := Start(context.Background(), cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Serve(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	_, port, err := net.SplitHostPort(app.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(seed.Certificate())
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	defer client.CloseIdleConnections()
	resp, err := client.Get("https://127.0.0.1:" + port + "/v1/projects/alpha/auth/me")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("TLS project route returned %d", resp.StatusCode)
	}
}
