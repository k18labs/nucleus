package s3

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func testConfig() Config {
	return Config{
		Endpoint: "https://objects.example.test", Region: "us-west-2",
		Bucket: "nucleus-objects", Prefix: "nucleus/private",
		MaxObjectBytes: 64 << 20, PartSize: 8 << 20, Concurrency: 1,
		RequestTimeout: 30 * time.Second, UploadReservationTTL: 15 * time.Minute,
	}
}

func TestConfigRejectsUnsafeValuesWithoutPrintingThem(t *testing.T) {
	const marker = "private-review-marker"
	for _, run := range []struct {
		name, field string
		mutate      func(*Config)
	}{
		{"bucket missing", "bucket", func(c *Config) { c.Bucket = "" }},
		{"bucket upper case", "bucket", func(c *Config) { c.Bucket = "Invalid-" + marker }},
		{"bucket has adjacent periods", "bucket", func(c *Config) { c.Bucket = "nucleus..objects" }},
		{"bucket looks like IP", "bucket", func(c *Config) { c.Bucket = "127.0.0.1" }},
		{"reserved bucket alias", "bucket", func(c *Config) { c.Bucket = "nucleus-s3alias" }},
		{"account bucket mismatches region", "bucket", func(c *Config) { c.Bucket = "nucleus-objects-123456789012-us-east-1-an" }},
		{"region missing", "region", func(c *Config) { c.Region = "" }},
		{"region with path", "region", func(c *Config) { c.Region = marker + "/../" }},
		{"empty namespace", "prefix", func(c *Config) { c.Prefix = "" }},
		{"escaped separator", "prefix", func(c *Config) { c.Prefix = marker + "%2fprivate" }},
		{"traversal segment", "prefix", func(c *Config) { c.Prefix = marker + "/../private" }},
		{"trailing separator", "prefix", func(c *Config) { c.Prefix = marker + "/" }},
		{"wildcard prefix", "prefix", func(c *Config) { c.Prefix = marker + "/*" }},
		{"userinfo", "endpoint", func(c *Config) { c.Endpoint = "https://user:" + marker + "@objects.example.test" }},
		{"query", "endpoint", func(c *Config) { c.Endpoint += "?token=" + marker }},
		{"fragment", "endpoint", func(c *Config) { c.Endpoint += "#" + marker }},
		{"endpoint path", "endpoint", func(c *Config) { c.Endpoint += "/" + marker }},
		{"empty port", "endpoint", func(c *Config) { c.Endpoint += ":" }},
		{"invalid port", "endpoint", func(c *Config) { c.Endpoint += ":99999" }},
		{"bracketed IPv4", "endpoint", func(c *Config) { c.Endpoint = "https://[127.0.0.1]:9000" }},
		{"http remote", "endpoint", func(c *Config) { c.Endpoint = "http://" + marker + ".example.test" }},
		{"http remote opt-in", "endpoint", func(c *Config) { c.Endpoint = "http://192.0.2.21"; c.AllowInsecureLoopback = true; c.PathStyle = true }},
		{"loopback HTTP without opt-in", "endpoint", func(c *Config) { c.Endpoint = "http://127.0.0.1:9000"; c.PathStyle = true }},
		{"loopback HTTP without path style", "path_style", func(c *Config) { c.Endpoint = "http://127.0.0.1:9000"; c.AllowInsecureLoopback = true }},
		{"object bound", "maximum object bytes", func(c *Config) { c.MaxObjectBytes = 1<<30 + 1 }},
		{"part too small", "part_size", func(c *Config) { c.PartSize = 5<<20 - 1 }},
		{"part too large", "part_size", func(c *Config) { c.PartSize = 64<<20 + 1 }},
		{"parallel transfer", "concurrency", func(c *Config) { c.Concurrency = 2 }},
		{"timeout too small", "request_timeout", func(c *Config) { c.RequestTimeout = time.Millisecond }},
		{"timeout too large", "request_timeout", func(c *Config) { c.RequestTimeout = 10*time.Minute + 1 }},
	} {
		t.Run(run.name, func(t *testing.T) {
			cfg := testConfig()
			run.mutate(&cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), run.field) {
				t.Fatalf("Validate() = %v, want a %s error", err, run.field)
			}
			if strings.Contains(err.Error(), marker) {
				t.Fatal("validation exposed a private configuration value")
			}
		})
	}
}

func TestConfigAcceptsAWSAndExplicitLoopbackEndpoints(t *testing.T) {
	for _, endpoint := range []string{"", "https://objects.example.test", "http://127.0.0.1:9000", "http://[::1]:9000"} {
		t.Run(endpoint, func(t *testing.T) {
			cfg := testConfig()
			cfg.Endpoint = endpoint
			cfg.PathStyle = strings.HasPrefix(endpoint, "http:")
			cfg.AllowInsecureLoopback = cfg.PathStyle
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestConfigAcceptsAccountRegionalBucket(t *testing.T) {
	cfg := testConfig()
	cfg.Bucket = "nucleus-objects-123456789012-us-west-2-an"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestNewHonorsCanceledConstruction(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	client, err := New(ctx, testConfig(), nil)
	if client != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("New() = %v, %v; want canceled", client, err)
	}
}
