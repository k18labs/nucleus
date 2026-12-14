package s3

import "github.com/k18labs/nucleus/internal/config/s3config"

// Config is the validated S3 configuration shared with application settings.
type Config = s3config.Config

const (
	DefaultPartSize       = s3config.DefaultPartSize
	DefaultConcurrency    = s3config.DefaultConcurrency
	DefaultRequestTimeout = s3config.DefaultRequestTimeout
)
