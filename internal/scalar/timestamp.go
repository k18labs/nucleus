// Package scalar defines scalar formats shared by record and expression validation.
package scalar

import (
	"errors"
	"regexp"
	"time"
)

var timestampPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

// ParseTimestamp returns a UTC instant in the supported RFC3339 nanosecond range.
func ParseTimestamp(text string) (time.Time, error) {
	if !timestampPattern.MatchString(text) {
		return time.Time{}, errors.New("expected an RFC3339 timestamp")
	}
	instant, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}, errors.New("expected an RFC3339 timestamp")
	}
	instant = instant.UTC()
	if instant.Year() < 0 || instant.Year() > 9999 {
		return time.Time{}, errors.New("timestamp is outside the supported UTC range")
	}
	return instant, nil
}
