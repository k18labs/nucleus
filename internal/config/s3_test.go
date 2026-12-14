package config

import (
	"strings"
	"testing"
	"time"
)

func TestLoadS3SettingsDoesNotInheritLocalPath(t *testing.T) {
	cfg, err := Load(strings.NewReader(`
[storage]
driver = "s3"
[storage.s3]
bucket = "nucleus-objects"
prefix = "installation/private"
region = "us-east-1"
endpoint = "http://127.0.0.1:59000"
path_style = true
allow_insecure_loopback = true
[limits]
storage_max_object_bytes = 4194304
`))
	if err != nil {
		t.Fatal(err)
	}
	client := cfg.Storage.S3Config(cfg.Limits.StorageMaxObjectBytes, cfg.Limits.StorageReservationTTL)
	if cfg.Storage.Driver != "s3" || cfg.Storage.Path != "" || client.Endpoint != "http://127.0.0.1:59000" ||
		client.Bucket != "nucleus-objects" || client.Prefix != "installation/private" || client.Region != "us-east-1" ||
		!client.PathStyle || !client.AllowInsecureLoopback || client.MaxObjectBytes != 4<<20 ||
		client.PartSize != 8<<20 || client.Concurrency != 1 || client.RequestTimeout != 30*time.Second || client.UploadReservationTTL != 15*time.Minute {
		t.Fatalf("unexpected storage configuration: %+v", cfg.Storage)
	}
}

func TestLoadRejectsConflictingAndSecretBearingStorageSettings(t *testing.T) {
	const marker = "private-storage-marker"
	const valid = "[storage]\ndriver='s3'\n[storage.s3]\nbucket='nucleus-objects'\nregion='us-east-1'\nprefix='nucleus/private'\n"
	for _, tc := range []struct{ name, toml, diagnostic string }{
		{"path on s3", strings.Replace(valid, "driver='s3'", "driver='s3'\npath='./blobs'", 1), "storage.path"},
		{"explicit blank path on s3", strings.Replace(valid, "driver='s3'", "driver='s3'\npath=''", 1), "storage.path"},
		{"S3 config on local", "[storage]\ndriver='local'\n[storage.s3]\npath_style=false", "storage.s3"},
		{"empty S3 table on local", "[storage.s3]\n", "storage.s3"},
		{"missing S3 config", "[storage]\ndriver='s3'", "bucket"},
		{"explicit zero transfer settings", valid + "part_size=0", "part_size"},
		{"invalid custom endpoint", valid + "endpoint='https://test:" + marker + "@example.test'", "endpoint"},
		{"credential TOML", valid + "secret_access_key='" + marker + "'", "unknown key"},
		{"unknown driver", "[storage]\ndriver='" + marker + "'", "storage.driver"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(strings.NewReader(tc.toml))
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("Load() = %v, want %q", err, tc.diagnostic)
			}
			if strings.Contains(err.Error(), marker) {
				t.Fatal("Load exposed a private config value")
			}
		})
	}
}
