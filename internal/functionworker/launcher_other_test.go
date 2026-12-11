//go:build !linux || (!amd64 && !arm64)

package functionworker

import (
	"context"
	"errors"
	"testing"
)

func TestInvokeUnavailableOutsideSupportedLinuxArchitectures(t *testing.T) {
	if _, err := Invoke(context.Background(), nil, nil, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Invoke on unsupported platform = %v, want ErrUnavailable", err)
	}
}
