package core

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestS3ServeRejectsBeforeOpeningDatabase(t *testing.T) {
	cfg := testConfig(t)
	cfg.Storage.Driver = "s3"
	cfg.Storage.Path = ""
	cfg.Server.Listen = "invalid listener"
	app, err := Start(t.Context(), cfg, discardLogger())
	if app != nil {
		_ = app.Close()
		t.Fatal("unwired S3 runtime became active")
	}
	if err == nil || !strings.Contains(err.Error(), "S3 object storage is unavailable") || !strings.Contains(err.Error(), "storage.driver") {
		t.Fatalf("S3 startup returned %v", err)
	}
	if _, err := os.Stat(cfg.Database.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("S3 startup touched the database: %v", err)
	}
}
