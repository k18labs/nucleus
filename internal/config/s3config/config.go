package s3config

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultPartSize       = 8 << 20
	DefaultConcurrency    = 1
	DefaultRequestTimeout = 30 * time.Second
)

// Config contains non-credential S3 settings. The object limit comes from
// the shared storage service configuration.
type Config struct {
	Endpoint              string        `toml:"endpoint,omitempty"`
	Region                string        `toml:"region"`
	Bucket                string        `toml:"bucket"`
	Prefix                string        `toml:"prefix"`
	PathStyle             bool          `toml:"path_style,omitempty"`
	AllowInsecureLoopback bool          `toml:"allow_insecure_loopback,omitempty"`
	MaxObjectBytes        int64         `toml:"-"`
	UploadReservationTTL  time.Duration `toml:"-"`
	PartSize              int64         `toml:"part_size"`
	Concurrency           int           `toml:"concurrency"`
	RequestTimeout        time.Duration `toml:"request_timeout"`
}

var (
	bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	accountBucket = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*-[0-9]{12}$`)
	ipv4Pattern   = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,3}){3}$`)
	dnsLabel      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	regionPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	prefixSegment = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// Validate checks settings without resolving credentials or making requests.
func (cfg Config) Validate() error {
	if !validBucket(cfg.Bucket, cfg.Region) {
		return errors.New("S3 bucket must be a valid general-purpose bucket name")
	}
	if len(cfg.Region) > 64 || !regionPattern.MatchString(cfg.Region) {
		return errors.New("S3 region must be a nonempty lowercase region name")
	}
	if !validPrefix(cfg.Prefix) {
		return errors.New("S3 prefix must contain one or more slash-separated path-safe segments")
	}
	if cfg.MaxObjectBytes < 1 || cfg.MaxObjectBytes > 1<<30 {
		return errors.New("S3 maximum object bytes must be between 1 byte and 1 GiB")
	}
	if cfg.UploadReservationTTL < time.Second || cfg.UploadReservationTTL > 24*time.Hour {
		return errors.New("S3 upload reservation lifetime must be between 1 second and 24 hours")
	}
	if cfg.PartSize < 5<<20 || cfg.PartSize > 64<<20 {
		return errors.New("S3 part_size must be between 5 MiB and 64 MiB")
	}
	if cfg.Concurrency != DefaultConcurrency {
		return errors.New("S3 concurrency must be 1")
	}
	if cfg.RequestTimeout < time.Second || cfg.RequestTimeout > 10*time.Minute {
		return errors.New("S3 request_timeout must be between 1 second and 10 minutes")
	}
	return cfg.validateEndpoint()
}

func validBucket(name, region string) bool {
	if !bucketPattern.MatchString(name) || strings.Contains(name, "..") || ipv4Pattern.MatchString(name) {
		return false
	}
	for _, reserved := range []string{"xn--", "sthree-", "amzn-s3-demo-"} {
		if strings.HasPrefix(name, reserved) {
			return false
		}
	}
	for _, reserved := range []string{"-s3alias", "--ol-s3", ".mrap", "--x-s3", "--table-s3"} {
		if strings.HasSuffix(name, reserved) {
			return false
		}
	}
	if strings.HasSuffix(name, "-an") {
		beforeRegion, found := strings.CutSuffix(name, "-"+region+"-an")
		return found && accountBucket.MatchString(beforeRegion)
	}
	return true
}

func validPrefix(prefix string) bool {
	if len(prefix) < 1 || len(prefix) > 256 {
		return false
	}
	for _, part := range strings.Split(prefix, "/") {
		if !prefixSegment.MatchString(part) {
			return false
		}
	}
	return true
}

func (cfg Config) validateEndpoint() error {
	if cfg.Endpoint == "" && !cfg.AllowInsecureLoopback {
		return nil
	}
	endpoint, err := url.Parse(cfg.Endpoint)
	if err != nil || strings.TrimSpace(cfg.Endpoint) != cfg.Endpoint || strings.ContainsAny(cfg.Endpoint, "?#\\") ||
		endpoint.User != nil || endpoint.Opaque != "" || (endpoint.Path != "" && endpoint.Path != "/") ||
		endpoint.RawPath != "" || !validEndpointHost(endpoint) {
		return errors.New("S3 endpoint must be an HTTP(S) origin without credentials, path, query, or fragment")
	}
	if endpoint.Scheme == "https" && !cfg.AllowInsecureLoopback {
		return nil
	}
	ip, _ := netip.ParseAddr(endpoint.Hostname())
	if endpoint.Scheme != "http" || !cfg.AllowInsecureLoopback || !ip.IsLoopback() {
		return errors.New("S3 endpoint requires HTTPS or explicit HTTP loopback for testing")
	}
	if !cfg.PathStyle {
		return errors.New("S3 path_style is required for HTTP loopback endpoints")
	}
	return nil
}

func validEndpointHost(endpoint *url.URL) bool {
	host := endpoint.Hostname()
	if host == "" || strings.HasSuffix(endpoint.Host, ":") {
		return false
	}
	if port := endpoint.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == "" && (ip.Is4() || strings.HasPrefix(endpoint.Host, "["))
	}
	if len(host) > 253 || strings.HasPrefix(endpoint.Host, "[") {
		return false
	}
	for _, part := range strings.Split(strings.ToLower(host), ".") {
		if !dnsLabel.MatchString(part) {
			return false
		}
	}
	return true
}
